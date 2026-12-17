package encryption

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
)

const (
	testPoolGUID = "1234567890"
	listCommand  = "zfs list -H -d 1 -o name,encryptionroot,keystatus metal"
	guidCommand  = "zpool get -H -p -o value guid metal"
	tpmCommand   = "systemd-creds has-tpm2 --quiet"
)

var testKey = strings.Repeat("k", keySize)

// fakeRunner answers commands from a table and records each command with its input.
type fakeRunner struct {
	outputs map[string]string
	errors  map[string]error
	calls   []string
	inputs  map[string]string
}

func newFakeRunner(outputs map[string]string) *fakeRunner {
	return &fakeRunner{outputs: outputs, errors: map[string]error{}, inputs: map[string]string{}}
}

func (runner *fakeRunner) Output(_ context.Context, name string, args ...string) (string, error) {
	command := strings.Join(append([]string{name}, args...), " ")
	runner.calls = append(runner.calls, command)
	return runner.outputs[command], runner.errors[command]
}

func (runner *fakeRunner) OutputWithInput(ctx context.Context, input, name string, args ...string) (string, error) {
	output, err := runner.Output(ctx, name, args...)
	runner.inputs[runner.calls[len(runner.calls)-1]] = input
	return output, err
}

func lockedPool() map[string]string {
	return map[string]string{
		listCommand: "metal\t-\t-\n" +
			"metal/images\tmetal/images\tunavailable\n" +
			"metal/state\t-\t-\n" +
			"metal/vms\tmetal/vms\tunavailable\n",
		guidCommand: testPoolGUID + "\n",
	}
}

func envelope(t *testing.T, poolGUID string, key string) []byte {
	t.Helper()
	return []byte(`{"version":1,"pool_guid":"` + poolGUID + `","key":"` + base64.StdEncoding.EncodeToString([]byte(key)) + `"}`)
}

func TestStatusOfUnencryptedPoolReadsNoKeyProperties(t *testing.T) {
	runner := newFakeRunner(map[string]string{listCommand: "metal\t-\t-\nmetal/vms\t-\t-\n"})
	runner.errors[tpmCommand] = errors.New("no TPM")

	status, err := newKeystore(context.Background(), "metal", runner, slog.Default()).Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status != (Status{}) {
		t.Fatalf("status = %+v, want an unencrypted pool", status)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("calls = %v, want only the TPM check and the key status", runner.calls)
	}
}

func TestStatusReportsLockedPoolWithKMSCopy(t *testing.T) {
	outputs := lockedPool()
	outputs["zfs get -H -o property,value org.frappe.metal:kms-ciphertext,org.frappe.metal:kms-key-arn metal"] = "org.frappe.metal:kms-ciphertext\tc2VjcmV0\norg.frappe.metal:kms-key-arn\t-\n"

	status, err := newKeystore(context.Background(), "metal", newFakeRunner(outputs), slog.Default()).Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := Status{IsEncrypted: true, IsLocked: true, KMSCiphertext: "c2VjcmV0"}
	if status != want {
		t.Fatalf("status = %+v, want %+v", status, want)
	}
}

func TestUnlockWithTPMSkipsLoadedKeys(t *testing.T) {
	runner := newFakeRunner(map[string]string{listCommand: "metal\t-\t-\nmetal/vms\tmetal/vms\tavailable\n"})

	if err := newKeystore(context.Background(), "metal", runner, slog.Default()).UnlockWithTPM(context.Background()); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(runner.calls, func(call string) bool { return strings.Contains(call, "decrypt") }) {
		t.Fatalf("calls = %v, want no TPM unseal for loaded keys", runner.calls)
	}
}

func TestUnlockWithTPMLoadsEachLockedRootThenMounts(t *testing.T) {
	outputs := lockedPool()
	outputs["zfs get -H -o property,value org.frappe.metal:tpm-credential metal"] = "org.frappe.metal:tpm-credential\tY3JlZGVudGlhbA==\n"
	outputs["systemd-creds decrypt --name= --newline=no - -"] = testKey
	runner := newFakeRunner(outputs)

	if err := newKeystore(context.Background(), "metal", runner, slog.Default()).UnlockWithTPM(context.Background()); err != nil {
		t.Fatal(err)
	}
	if runner.inputs["systemd-creds decrypt --name= --newline=no - -"] != "Y3JlZGVudGlhbA==" {
		t.Fatal("the TPM unseal did not read the stored credential")
	}
	for _, root := range []string{"metal/images", "metal/vms"} {
		if runner.inputs["zfs load-key "+root] != testKey {
			t.Fatalf("%s was not loaded with the unsealed key", root)
		}
	}
	if runner.calls[len(runner.calls)-1] != "zfs mount -a" {
		t.Fatalf("calls = %v, want a mount after the key loads", runner.calls)
	}
}

func TestUnlockWithEnvelopeRejectsAnotherPool(t *testing.T) {
	runner := newFakeRunner(lockedPool())

	err := newKeystore(context.Background(), "metal", runner, slog.Default()).UnlockWithEnvelope(context.Background(), envelope(t, "999", testKey))
	if !errors.Is(err, ErrInvalidEnvelope) {
		t.Fatalf("error = %v, want ErrInvalidEnvelope", err)
	}
	if slices.ContainsFunc(runner.calls, func(call string) bool { return strings.Contains(call, "load-key") }) {
		t.Fatalf("calls = %v, want no key load", runner.calls)
	}
}

func TestUnlockWithEnvelopeSealsKeyOnlyOnTPMHost(t *testing.T) {
	sealCommand := "systemd-creds encrypt --with-key=tpm2 --tpm2-pcrs= --name= - -"
	for _, hasTPM := range []bool{true, false} {
		outputs := lockedPool()
		outputs[sealCommand] = "bmV3\nY3JlZA==\n"
		runner := newFakeRunner(outputs)
		if !hasTPM {
			runner.errors[tpmCommand] = errors.New("no TPM")
		}

		if err := newKeystore(context.Background(), "metal", runner, slog.Default()).UnlockWithEnvelope(context.Background(), envelope(t, testPoolGUID, testKey)); err != nil {
			t.Fatal(err)
		}
		if runner.inputs["zfs load-key metal/vms"] != testKey {
			t.Fatal("metal/vms was not loaded with the envelope key")
		}
		isStored := slices.Contains(runner.calls, "zfs set org.frappe.metal:tpm-credential=bmV3Y3JlZA== metal")
		if isStored != hasTPM {
			t.Fatalf("has TPM %v: TPM copy stored = %v, calls = %v", hasTPM, isStored, runner.calls)
		}
	}
}

func TestUnlockWithEnvelopeSucceedsWhenTPMSealFails(t *testing.T) {
	runner := newFakeRunner(lockedPool())
	runner.errors["systemd-creds encrypt --with-key=tpm2 --tpm2-pcrs= --name= - -"] = errors.New("TPM failure")

	if err := newKeystore(context.Background(), "metal", runner, slog.Default()).UnlockWithEnvelope(context.Background(), envelope(t, testPoolGUID, testKey)); err != nil {
		t.Fatalf("error = %v, want an unlock that ends the locked server", err)
	}
}

func TestKeyFromEnvelopeRejectsInvalidEnvelopes(t *testing.T) {
	cases := map[string][]byte{
		"not JSON":      []byte("key"),
		"old version":   []byte(`{"version":0,"pool_guid":"` + testPoolGUID + `","key":""}`),
		"short key":     envelope(t, testPoolGUID, "short"),
		"no base64 key": []byte(`{"version":1,"pool_guid":"` + testPoolGUID + `","key":"%%%"}`),
	}
	for name, plaintext := range cases {
		if _, err := keyFromEnvelope(plaintext, testPoolGUID); !errors.Is(err, ErrInvalidEnvelope) {
			t.Errorf("%s: error = %v, want ErrInvalidEnvelope", name, err)
		}
	}
}
