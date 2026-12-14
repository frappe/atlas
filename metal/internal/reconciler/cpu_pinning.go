package reconciler

import (
	"context"
	"log/slog"
	"time"

	"github.com/frappe/atlas/metal/internal/telemetry"
)

// CPUPinningManager pins every VM to its CPUs.
type CPUPinningManager interface {
	PinCPUs(ctx context.Context) error
}

// CPUPinningReconciler pins VMs on an interval and on Wake. Starts pin every VM too, so a pass
// mostly moves VMs after stops and corrects pins that drifted.
type CPUPinningReconciler struct {
	passScheduler

	manager CPUPinningManager
	logger  *slog.Logger
}

// NewCPUPinningReconciler returns a CPU pinning reconciler that runs at interval.
func NewCPUPinningReconciler(manager CPUPinningManager, interval time.Duration, registry *telemetry.Registry, logger *slog.Logger) *CPUPinningReconciler {
	if logger == nil {
		logger = slog.Default()
	}
	return &CPUPinningReconciler{passScheduler: newPassScheduler("cpu_pinning", interval, registry), manager: manager, logger: logger}
}

// Run pins VMs until ctx is canceled.
func (reconciler *CPUPinningReconciler) Run(ctx context.Context) {
	reconciler.run(ctx, reconciler.pin)
}

func (reconciler *CPUPinningReconciler) pin(ctx context.Context) {
	if err := reconciler.manager.PinCPUs(ctx); err != nil && ctx.Err() == nil {
		reconciler.countFailure()
		reconciler.logger.Error("CPU pinning failed", "error", err)
	}
}
