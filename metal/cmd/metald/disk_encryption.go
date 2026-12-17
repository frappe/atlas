package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/frappe/atlas/metal/internal/api"
	"github.com/frappe/atlas/metal/internal/platform"
	"github.com/frappe/atlas/metal/internal/storage/encryption"
	"github.com/frappe/atlas/metal/internal/telemetry"
)

// unlockDataWithTPM unlocks locked data with the TPM copy of the key and mounts
// it. isLocked reports that the data stays locked until Atlas sends the KMS copy.
func unlockDataWithTPM(ctx context.Context, keystore *encryption.Keystore, logger *slog.Logger) (isLocked bool, err error) {
	status, err := keystore.Status(ctx)
	if err != nil || !status.IsEncrypted {
		return false, err
	}
	if !status.IsLocked {
		return false, keystore.Mount(ctx)
	}
	if !keystore.HasTPM() {
		logger.Warn("the data is locked and the host has no TPM: waiting for Atlas to send the key")
		return true, nil
	}
	if err := keystore.UnlockWithTPM(ctx); err != nil {
		logger.Error("could not unlock the data with the TPM: waiting for Atlas to send the key", "error", err)
		return true, nil
	}
	logger.Info("unlocked the data with the TPM")
	return false, nil
}

// errDataUnlocked makes metald exit with a failure code after the unlock, so
// systemd starts it again also on hosts whose unit has Restart=on-failure.
var errDataUnlocked = errors.New("the data is unlocked: restarting metald")

// serveUntilUnlocked serves only the disk encryption API until Atlas unlocks the data.
// It then returns errDataUnlocked, and systemd starts metald again on the unlocked data.
func serveUntilUnlocked(
	logger *slog.Logger,
	keystore *encryption.Keystore,
	descriptorStore *platform.FileDescriptorStore,
	tlsConfigurations tlsConfigurations,
	listener, coordinationListener net.Listener,
) error {
	registry := telemetry.NewRegistry(logger)
	unlocked := make(chan struct{})
	server, err := api.NewLocked(api.Config{Logger: logger, Telemetry: registry, Versions: api.Versions{MetaldVersion: version}}, keystore, func() { close(unlocked) })
	if err != nil {
		return fmt.Errorf("configure locked API: %w", err)
	}
	coordinationServer, err := api.NewLockedCoordination(logger, registry)
	if err != nil {
		return fmt.Errorf("configure locked coordination API: %w", err)
	}

	watchdogContext, stopWatchdog := context.WithCancel(context.Background())
	defer stopWatchdog()
	go platform.RunWatchdog(watchdogContext)

	serverErrors := make(chan error, 2)
	go func() { serverErrors <- server.Serve(tls.NewListener(listener, tlsConfigurations.api)) }()
	go func() {
		serverErrors <- coordinationServer.Serve(tls.NewListener(coordinationListener, tlsConfigurations.coordination))
	}()
	// The upgrade script waits for this status, so a locked host can still take a new metald.
	if err := descriptorStore.SetStatus("ready " + version); err != nil {
		logger.Warn("could not set the service status", "error", err)
	}

	signalContext, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	var serveError error
	select {
	case <-unlocked:
		logger.Info("Atlas unlocked the data: restarting metald")
		serveError = errDataUnlocked
	case <-signalContext.Done():
		logger.Info("metald shutdown requested")
	case serveError = <-serverErrors:
	}

	if err := descriptorStore.SetStatus("stopping"); err != nil {
		logger.Warn("could not set the service status", "error", err)
	}
	shutdownContext, cancelShutdown := context.WithTimeout(context.Background(), gracefulShutdownTimeout)
	defer cancelShutdown()
	return errors.Join(
		ignoreServerClosed(serveError),
		ignoreServerClosed(server.Shutdown(shutdownContext)),
		ignoreServerClosed(coordinationServer.Shutdown(shutdownContext)),
	)
}

func ignoreServerClosed(err error) error {
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
