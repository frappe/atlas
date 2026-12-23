// Package encryption unlocks the encrypted data datasets of the Metal pool.
//
// Every encryption root uses one raw 32-byte key. The pool root stores two
// copies of it as user properties: one sealed to the host TPM and one that only
// the Atlas KMS key can decrypt. The key itself is never written to a file.
package encryption

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"

	"github.com/frappe/atlas/metal/internal/platform"
)

const (
	tpmCredentialProperty = "org.frappe.metal:tpm-credential"
	kmsCiphertextProperty = "org.frappe.metal:kms-ciphertext"
	kmsKeyARNProperty     = "org.frappe.metal:kms-key-arn"

	envelopeVersion = 1
	keySize         = 32
)

// ErrInvalidEnvelope reports a KMS plaintext that does not belong to this pool.
var ErrInvalidEnvelope = errors.New("encryption: invalid key envelope")

// Status describes the encryption state of the pool.
type Status struct {
	IsEncrypted bool
	IsLocked    bool
	// KMSCiphertext and KMSKeyARN are empty when setup stored no KMS copy.
	KMSCiphertext string
	KMSKeyARN     string
}

// commandRunner runs the zfs, zpool and systemd-creds commands.
type commandRunner interface {
	Output(ctx context.Context, name string, args ...string) (string, error)
	OutputWithInput(ctx context.Context, input, name string, args ...string) (string, error)
}

// Keystore loads the data key of one pool. It checks for a TPM once, at creation.
type Keystore struct {
	pool   string
	runner commandRunner
	hasTPM bool
	logger *slog.Logger
	// unlock serializes key loads, so two unlock requests never race on one root.
	unlock sync.Mutex
}

// NewKeystore returns the keystore of a pool.
func NewKeystore(ctx context.Context, pool string, logger *slog.Logger) *Keystore {
	return newKeystore(ctx, pool, platform.HostRunner{}, logger)
}

func newKeystore(ctx context.Context, pool string, runner commandRunner, logger *slog.Logger) *Keystore {
	_, err := runner.Output(ctx, "systemd-creds", "has-tpm2", "--quiet")
	if _, deviceError := os.Stat("/dev/tpmrm0"); err != nil && deviceError == nil {
		logger.Warn("the host has a TPM that systemd cannot use, see systemd-creds has-tpm2", "error", err)
	}
	return &Keystore{pool: pool, runner: runner, hasTPM: err == nil, logger: logger}
}

// HasTPM reports whether the host has a usable TPM 2.0.
func (keystore *Keystore) HasTPM() bool {
	return keystore.hasTPM
}

// Status reads the key state and the stored KMS copy.
func (keystore *Keystore) Status(ctx context.Context) (Status, error) {
	roots, err := keystore.encryptionRoots(ctx)
	if err != nil {
		return Status{}, err
	}
	status := Status{IsEncrypted: len(roots) > 0}
	for _, isLoaded := range roots {
		status.IsLocked = status.IsLocked || !isLoaded
	}
	if !status.IsEncrypted {
		return status, nil
	}

	properties, err := keystore.properties(ctx, kmsCiphertextProperty, kmsKeyARNProperty)
	if err != nil {
		return Status{}, err
	}
	status.KMSCiphertext, status.KMSKeyARN = properties[kmsCiphertextProperty], properties[kmsKeyARNProperty]
	return status, nil
}

// UnlockWithTPM loads the key from the TPM copy. It does nothing when the
// keys are already loaded, such as after a metald restart.
func (keystore *Keystore) UnlockWithTPM(ctx context.Context) error {
	keystore.unlock.Lock()
	defer keystore.unlock.Unlock()

	roots, err := keystore.lockedRoots(ctx)
	if err != nil || len(roots) == 0 {
		return err
	}
	if !keystore.hasTPM {
		return errors.New("the host has no TPM")
	}

	properties, err := keystore.properties(ctx, tpmCredentialProperty)
	if err != nil {
		return err
	}
	credential := properties[tpmCredentialProperty]
	if credential == "" {
		return errors.New("the pool has no TPM copy of the key")
	}
	key, err := keystore.runner.OutputWithInput(ctx, credential, "systemd-creds", "decrypt", "--name=", "--newline=no", "-", "-")
	if err != nil {
		return fmt.Errorf("unseal the TPM copy: %w", err)
	}
	return keystore.loadKey(ctx, roots, key)
}

// UnlockWithEnvelope loads the key from the KMS plaintext that Atlas sends.
// A TPM host then seals the key to its own TPM, so its next boot needs no KMS.
func (keystore *Keystore) UnlockWithEnvelope(ctx context.Context, plaintext []byte) error {
	keystore.unlock.Lock()
	defer keystore.unlock.Unlock()

	poolGUID, err := keystore.poolGUID(ctx)
	if err != nil {
		return err
	}
	key, err := keyFromEnvelope(plaintext, poolGUID)
	if err != nil {
		return err
	}

	roots, err := keystore.lockedRoots(ctx)
	if err != nil {
		return err
	}
	if err := keystore.loadKey(ctx, roots, key); err != nil {
		return err
	}
	// The data is unlocked either way. Without a TPM copy, the next boot uses KMS again.
	if keystore.hasTPM {
		if err := keystore.sealToTPM(ctx, key); err != nil {
			keystore.logger.Error("could not seal the key to the TPM", "error", err)
		}
	}
	return nil
}

// Mount mounts the unlocked datasets. A restart can follow a key load that did not mount.
func (keystore *Keystore) Mount(ctx context.Context) error {
	if _, err := keystore.runner.Output(ctx, "zfs", "mount", "-a"); err != nil {
		return fmt.Errorf("mount the unlocked datasets: %w", err)
	}
	return nil
}

func (keystore *Keystore) loadKey(ctx context.Context, roots []string, key string) error {
	for _, root := range roots {
		if _, err := keystore.runner.OutputWithInput(ctx, key, "zfs", "load-key", root); err != nil {
			return fmt.Errorf("load the key of %s: %w", root, err)
		}
	}
	return keystore.Mount(ctx)
}

func (keystore *Keystore) sealToTPM(ctx context.Context, key string) error {
	credential, err := keystore.runner.OutputWithInput(ctx, key, "systemd-creds", "encrypt", "--with-key=tpm2", "--tpm2-pcrs=", "--name=", "-", "-")
	if err != nil {
		return fmt.Errorf("seal the key to the TPM: %w", err)
	}
	property := tpmCredentialProperty + "=" + strings.Join(strings.Fields(credential), "")
	if _, err := keystore.runner.Output(ctx, "zfs", "set", property, keystore.pool); err != nil {
		return fmt.Errorf("store the TPM copy: %w", err)
	}
	return nil
}

func (keystore *Keystore) lockedRoots(ctx context.Context) ([]string, error) {
	roots, err := keystore.encryptionRoots(ctx)
	if err != nil {
		return nil, err
	}
	var locked []string
	for root, isLoaded := range roots {
		if !isLoaded {
			locked = append(locked, root)
		}
	}
	return locked, nil
}

// encryptionRoots maps each encryption root below the pool to whether its key is loaded.
func (keystore *Keystore) encryptionRoots(ctx context.Context) (map[string]bool, error) {
	output, err := keystore.runner.Output(ctx, "zfs", "list", "-H", "-d", "1", "-o", "name,encryptionroot,keystatus", keystore.pool)
	if err != nil {
		return nil, fmt.Errorf("read the key status: %w", err)
	}
	roots := map[string]bool{}
	for line := range strings.Lines(output) {
		fields := strings.Split(strings.TrimSpace(line), "\t")
		if len(fields) != 3 {
			return nil, fmt.Errorf("unexpected zfs list line %q", line)
		}
		if fields[0] == fields[1] {
			roots[fields[0]] = fields[2] == "available"
		}
	}
	return roots, nil
}

func (keystore *Keystore) poolGUID(ctx context.Context) (string, error) {
	output, err := keystore.runner.Output(ctx, "zpool", "get", "-H", "-p", "-o", "value", "guid", keystore.pool)
	if err != nil {
		return "", fmt.Errorf("read the pool GUID: %w", err)
	}
	return strings.TrimSpace(output), nil
}

// properties reads user properties of the pool root. An unset property is empty.
func (keystore *Keystore) properties(ctx context.Context, names ...string) (map[string]string, error) {
	output, err := keystore.runner.Output(ctx, "zfs", "get", "-H", "-o", "property,value", strings.Join(names, ","), keystore.pool)
	if err != nil {
		return nil, fmt.Errorf("read the key properties: %w", err)
	}
	propertyValues := map[string]string{}
	for line := range strings.Lines(output) {
		name, value, _ := strings.Cut(strings.TrimRight(line, "\n"), "\t")
		if value != "-" {
			propertyValues[name] = value
		}
	}
	return propertyValues, nil
}

// keyFromEnvelope checks that the KMS plaintext is for this pool and returns the raw key.
func keyFromEnvelope(plaintext []byte, poolGUID string) (string, error) {
	var envelope struct {
		Version  int    `json:"version"`
		PoolGUID string `json:"pool_guid"`
		Key      string `json:"key"`
	}
	if err := json.Unmarshal(plaintext, &envelope); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidEnvelope, err)
	}
	if envelope.Version != envelopeVersion {
		return "", fmt.Errorf("%w: version %d is not supported", ErrInvalidEnvelope, envelope.Version)
	}
	if envelope.PoolGUID != poolGUID {
		return "", fmt.Errorf("%w: the envelope is for pool %s", ErrInvalidEnvelope, envelope.PoolGUID)
	}
	key, err := base64.StdEncoding.DecodeString(envelope.Key)
	if err != nil || len(key) != keySize {
		return "", fmt.Errorf("%w: the key is not %d bytes", ErrInvalidEnvelope, keySize)
	}
	return string(key), nil
}
