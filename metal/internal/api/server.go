// Package api serves the Metal HTTP API.
package api

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/frappe/atlas/metal/internal/console"
	"github.com/frappe/atlas/metal/internal/host"
	"github.com/frappe/atlas/metal/internal/metrics"
	"github.com/frappe/atlas/metal/internal/storage"
	"github.com/frappe/atlas/metal/internal/telemetry"
	"github.com/frappe/atlas/metal/internal/vm"
	"github.com/frappe/atlas/metal/internal/vm/migration"
)

// Config contains HTTP server configuration. The TLS listener authenticates the caller.
type Config struct {
	Logger    *slog.Logger
	Telemetry *telemetry.Registry
	// Versions are read at startup, because a binary upgrade restarts metald.
	Versions Versions
}

// SnapshotStore uploads and removes local image staging snapshots.
type SnapshotStore interface {
	StartUpload(ctx context.Context, snapshotID string, request storage.SnapshotUploadRequest) error
	UploadStatus(ctx context.Context, snapshotID string) (storage.SnapshotUploadStatus, error)
	DeleteSnapshot(ctx context.Context, snapshotID string) error
	PruneBackupBookmarks(ctx context.Context, virtualMachineID, keepBookmark string) error
}

// HostService synchronizes controller-owned host state and reports capacity.
type HostService interface {
	Synchronize(context.Context, host.DesiredState) (host.SyncResult, error)
	Capacity(context.Context) (host.Capacity, error)
}

// SerialBroker streams a virtual machine serial console to one viewer.
type SerialBroker interface {
	Attach(ctx context.Context, id string, client io.ReadWriter, resize <-chan console.Winsize) error
}

// VirtualMachineManager owns virtual machine state and operations.
type VirtualMachineManager interface {
	Create(context.Context, string, vm.Specification) (vm.Information, error)
	Information(context.Context, string) (vm.Information, error)
	List(context.Context) ([]vm.Information, []string, error)
	SetPowerState(context.Context, string, vm.State) error
	RequestRestart(context.Context, string) error
	EnableRescueMode(context.Context, string, vm.Image) error
	DisableRescueMode(context.Context, string) error
	SetKernel(context.Context, string, string, string) error
	SetCompute(context.Context, string, vm.Compute) error
	ResetCPUBurst(context.Context, string) error
	CPUBurstStatus(context.Context, string) (vm.CPUBurstStatus, error)
	SetDisk(context.Context, string, int, vm.Disk) error
	Resize(context.Context, string, vm.Compute, int) error
	SetNetwork(context.Context, string, vm.NetworkConfiguration) error
	ReplaceSSHKeys(context.Context, string, []string) (bool, error)
	ReplaceMetadata(context.Context, string, map[string]string) (bool, error)
	Delete(context.Context, string) error
	CreateSnapshot(context.Context, string, vm.SnapshotOptions) (vm.StagedSnapshot, error)
	OffloadSleepState(context.Context, string, vm.SleepStateRequest) error
	RefreshSleepState(context.Context, string, vm.SleepStateRequest) error
	ConnectSSH(ctx context.Context, id, sessionID string) (vm.SSHSession, error)
}

// MigrationManager owns this host's migration records and reservations.
type MigrationManager interface {
	CreateDestination(ctx context.Context, migrationID, virtualMachineID, source string, resize *migration.Resize, hasMemorySnapshot, allowDiskOnlyFallback bool) (migration.DestinationProgress, error)
	DestinationStatus(ctx context.Context, migrationID string) (migration.DestinationProgress, error)
	RequestFinish(ctx context.Context, migrationID string) error
	AbortDestination(ctx context.Context, migrationID string) error
	DiscardDestination(ctx context.Context, migrationID string) error
	RestoreSource(ctx context.Context, migrationID, virtualMachineID string) error
	LockSource(ctx context.Context, migrationID, virtualMachineID string, allowSleepState bool) (migration.SourceDescription, error)
	NextSourceSnapshot(ctx context.Context, migrationID, virtualMachineID string, receivedSequence int) (migration.SourceSnapshot, error)
	StartSourceStream(ctx context.Context, migrationID, virtualMachineID string, sequence int, resumeToken string, throughputMiBps int) error
	StopSource(ctx context.Context, migrationID, virtualMachineID string, receivedSequence int, hasMemorySnapshot bool) (migration.SourceSnapshot, error)
	OpenSourceMemorySnapshotFile(ctx context.Context, migrationID, virtualMachineID string, sequence int, name string) (*os.File, error)
	OpenSourceKernel(ctx context.Context, migrationID, virtualMachineID string) (*os.File, error)
	StartSourceRollback(ctx context.Context, migrationID, virtualMachineID string) error
	DestroySource(ctx context.Context, migrationID, virtualMachineID string) error
	UnlockSource(ctx context.Context, migrationID, virtualMachineID string) error
}

// Dependencies contains services used by the HTTP handlers.
type Dependencies struct {
	MetricsStore          *metrics.Store
	VirtualMachineManager VirtualMachineManager
	MigrationManager      MigrationManager
	SnapshotStore         SnapshotStore
	WakeReconciler        func()
	HostService           HostService
	SerialBroker          SerialBroker
}

// Server owns the HTTP handlers and their dependencies.
type Server struct {
	metricsStore          *metrics.Store
	virtualMachineManager VirtualMachineManager
	migrationManager      MigrationManager
	snapshotStore         SnapshotStore
	wakeReconciler        func()
	hostService           HostService
	serialBroker          SerialBroker
	diskKeystore          DiskKeystore // set only on a locked host
	diskUnlocked          func()       // set only on a locked host
	logger                *slog.Logger
	telemetry             *telemetry.Registry
	versions              Versions
	// consoleShutdown ends when the HTTP server shuts down. http.Server does not
	// track a WebSocket after the upgrade, so each console waits for it.
	consoleShutdown context.Context
}

// New builds the HTTP server from explicit configuration and dependencies.
func New(configuration Config, dependencies Dependencies) (*http.Server, error) {
	if err := validateServerConfiguration(configuration, dependencies); err != nil {
		return nil, err
	}

	server := &Server{
		metricsStore:          dependencies.MetricsStore,
		virtualMachineManager: dependencies.VirtualMachineManager,
		migrationManager:      dependencies.MigrationManager,
		snapshotStore:         dependencies.SnapshotStore,
		wakeReconciler:        dependencies.WakeReconciler,
		hostService:           dependencies.HostService,
		serialBroker:          dependencies.SerialBroker,
		versions:              configuration.Versions,
	}
	if configuration.Logger == nil {
		configuration.Logger = slog.Default()
	}
	server.logger = configuration.Logger
	server.telemetry = configuration.Telemetry

	router := echo.New()
	router.HTTPErrorHandler = errorHandler

	// Correlation runs first, so every log line and error carries the same IDs.
	router.Use(correlationMiddleware)
	router.Use(server.logRequest)
	server.registerRoutes(router)

	httpServer := &http.Server{Handler: router}
	var stopConsoles context.CancelFunc
	server.consoleShutdown, stopConsoles = context.WithCancel(context.Background())
	httpServer.RegisterOnShutdown(stopConsoles)
	return httpServer, nil
}

// NewCoordination builds the mutual-TLS server used between Metal nodes.
// The listener enforces the client certificate before a request reaches it.
func NewCoordination(logger *slog.Logger, registry *telemetry.Registry, migrationManager MigrationManager) (*http.Server, error) {
	if migrationManager == nil || registry == nil {
		return nil, fmt.Errorf("migration manager and telemetry registry are required")
	}
	if logger == nil {
		logger = slog.Default()
	}
	server := &Server{migrationManager: migrationManager, logger: logger, telemetry: registry}
	router := echo.New()
	router.HTTPErrorHandler = errorHandler
	router.Use(correlationMiddleware)
	router.Use(server.logRequest)
	server.registerCoordinationRoutes(router)
	return &http.Server{Handler: router}, nil
}

// Frequent host syncs are counted without latency observations.
func (s *Server) logRequest(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		c.Set("logger", s.logger)
		startedAt := time.Now()

		err := next(c)
		duration := time.Since(startedAt)
		status := http.StatusOK
		if response, unwrapError := echo.UnwrapResponse(c.Response()); unwrapError == nil {
			status = response.Status
		}
		if err != nil {
			status = publicAPIError(err).status
		}

		method, route := c.Request().Method, c.Path()
		// Atlas syncs each host every 10 seconds, and metal_api_requests_total counts each sync,
		// so only a failed sync logs at info.
		level := slog.LevelInfo
		if route == "/v1/sync" && status < http.StatusBadRequest {
			level = slog.LevelDebug
		}
		s.logger.Log(c.Request().Context(), level, "API request",
			"method", method, "path", route, "status", status, "duration", duration,
			pathIdentifier(route, c.Param("id")),
			"request_id", requestID(c.Request().Context()),
			"operation_id", operationID(c.Request().Context()),
		)

		labels := telemetry.Labels{"route": route, "method": method, "status": strconv.Itoa(status)}
		s.telemetry.Count("metal_api_requests_total", 1, labels)
		s.telemetry.Count("metal_api_request_duration_seconds_total", duration.Seconds(), telemetry.Labels{"route": route, "method": method})
		if method != http.MethodGet && route != "/v1/sync" {
			s.telemetry.Observe("metal_api_request_duration_seconds", duration.Seconds(), labels)
		}
		return err
	}
}

func pathIdentifier(route, identifier string) slog.Attr {
	switch {
	case identifier == "":
		return slog.Attr{}
	case strings.HasPrefix(route, "/v1/vms/"):
		return slog.String("virtual_machine_id", identifier)
	case strings.HasPrefix(route, "/v1/snapshots/"):
		return slog.String("snapshot_id", identifier)
	case strings.HasPrefix(route, "/v1/migrations/"):
		return slog.String("migration_id", identifier)
	default:
		return slog.Attr{}
	}
}

// validateServerConfiguration rejects unsafe server configuration.
func validateServerConfiguration(configuration Config, dependencies Dependencies) error {
	if configuration.Telemetry == nil {
		return fmt.Errorf("telemetry registry is required")
	}
	if dependencies.MetricsStore == nil || dependencies.VirtualMachineManager == nil || dependencies.MigrationManager == nil || dependencies.SnapshotStore == nil || dependencies.WakeReconciler == nil || dependencies.HostService == nil || dependencies.SerialBroker == nil {
		return fmt.Errorf("API dependencies are required")
	}
	return nil
}
