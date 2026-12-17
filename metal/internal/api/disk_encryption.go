package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"

	"github.com/labstack/echo/v5"

	"github.com/frappe/atlas/metal/internal/storage/encryption"
	"github.com/frappe/atlas/metal/internal/telemetry"
)

// DiskKeystore reads the data encryption state and unlocks the data.
type DiskKeystore interface {
	Status(context.Context) (encryption.Status, error)
	UnlockWithEnvelope(ctx context.Context, plaintext []byte) error
}

// diskEncryptionResponse is the encryption state that Atlas needs to unlock the data.
type diskEncryptionResponse struct {
	IsEncrypted bool `json:"is_encrypted"`
	IsLocked    bool `json:"is_locked"`
	// KMSCiphertext is the Base64 key envelope that only the KMS key in KMSKeyARN can decrypt.
	KMSCiphertext string `json:"kms_ciphertext,omitempty"`
	KMSKeyARN     string `json:"kms_key_arn,omitempty"`
}

// unlockDiskRequest carries the KMS plaintext of the key envelope.
type unlockDiskRequest struct {
	// Envelope is the Base64 KMS plaintext: JSON with version, pool_guid and key.
	Envelope []byte `json:"envelope"`
}

// NewLocked builds the Atlas API of a host whose data is locked. It serves only
// the health check and the disk encryption routes, and answers each other route
// with 503 disk_locked. It calls unlocked once, after the data unlocks.
func NewLocked(configuration Config, keystore DiskKeystore, unlocked func()) (*http.Server, error) {
	if configuration.Telemetry == nil || keystore == nil || unlocked == nil {
		return nil, fmt.Errorf("telemetry registry, keystore and unlock callback are required")
	}

	server := &Server{diskKeystore: keystore, logger: configuration.Logger, telemetry: configuration.Telemetry, versions: configuration.Versions}
	if server.logger == nil {
		server.logger = slog.Default()
	}
	var unlockOnce sync.Once
	server.diskUnlocked = func() { unlockOnce.Do(unlocked) }

	router := newLockedRouter(server)
	router.GET("/health", server.checkHealth)
	router.GET("/v1/versions", server.getVersions)
	router.GET("/v1/disk-encryption", server.getDiskEncryption)
	router.POST("/v1/disk-encryption/unlock", server.unlockDisk)
	return &http.Server{Handler: router}, nil
}

// NewLockedCoordination builds the node coordination API of a host whose data is locked.
func NewLockedCoordination(logger *slog.Logger, registry *telemetry.Registry) (*http.Server, error) {
	if registry == nil {
		return nil, fmt.Errorf("telemetry registry is required")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &http.Server{Handler: newLockedRouter(&Server{logger: logger, telemetry: registry})}, nil
}

func newLockedRouter(server *Server) *echo.Echo {
	router := echo.New()
	router.HTTPErrorHandler = errorHandler
	router.Use(correlationMiddleware)
	router.Use(server.logRequest)
	router.Any("/*", rejectWhileLocked)
	return router
}

func rejectWhileLocked(*echo.Context) error {
	return newAPIError(http.StatusServiceUnavailable, "disk_locked", "the host data is locked")
}

// @Summary	Read the disk encryption state
// @Description	Return whether the data is encrypted and locked, and the KMS copy of the key that Atlas decrypts to unlock it.
// @ID			getDiskEncryption
// @Tags		Disk encryption
// @Produce	json
// @Success	200	{object}	diskEncryptionResponse
// @Failure	401	{object}	errorResponse
// @Failure	500	{object}	errorResponse
// @Router		/v1/disk-encryption [get]
func (s *Server) getDiskEncryption(c *echo.Context) error {
	status, err := s.diskKeystore.Status(c.Request().Context())
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, diskEncryptionResponse(status))
}

// @Summary	Unlock the host data
// @Description	Load the key from the KMS plaintext of the key envelope. A host with a TPM seals the key to it. metald then restarts on the unlocked data. Only a locked host serves this route.
// @ID			unlockDisk
// @Tags		Disk encryption
// @Accept		json
// @Param		request	body	unlockDiskRequest	true	"KMS plaintext"
// @Success	204	"Unlocked"
// @Failure	400	{object}	errorResponse
// @Failure	401	{object}	errorResponse
// @Failure	422	{object}	errorResponse
// @Failure	500	{object}	errorResponse
// @Router		/v1/disk-encryption/unlock [post]
func (s *Server) unlockDisk(c *echo.Context) error {
	var request unlockDiskRequest
	if err := decodeJSONRequest(c, &request); err != nil {
		return err
	}
	if len(request.Envelope) == 0 {
		return badRequest("envelope is required")
	}

	err := s.diskKeystore.UnlockWithEnvelope(c.Request().Context(), request.Envelope)
	if errors.Is(err, encryption.ErrInvalidEnvelope) {
		return fmt.Errorf("%w: %w", newAPIError(http.StatusUnprocessableEntity, "invalid_envelope", "the key envelope is not for this host"), err)
	}
	if err != nil {
		return err
	}
	s.diskUnlocked()
	return c.NoContent(http.StatusNoContent)
}
