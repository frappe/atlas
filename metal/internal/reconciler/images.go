package reconciler

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/frappe/atlas/metal/internal/storage"
	"github.com/frappe/atlas/metal/internal/telemetry"
	"github.com/frappe/atlas/metal/internal/vm"
)

const (
	// defaultImageReconcileTimeout bounds one image operation. Caching an image
	// downloads and imports it, so the limit is generous.
	defaultImageReconcileTimeout = 35 * time.Minute

	// defaultImageMaximumIdle is how long an image that host sync does not cache
	// stays on the host after its last VM start.
	defaultImageMaximumIdle = time.Hour

	// defaultSnapshotMaximumIdle is how long unused staging stays on the host.
	defaultSnapshotMaximumIdle = 48 * time.Hour

	// imageWorkers limits images cached at the same time. A warm build holds
	// its worker for about 5 minutes.
	imageWorkers = 5
)

// ImageStore reconciles and prunes local image artifacts.
type ImageStore interface {
	ImagePolicies(ctx context.Context) ([]vm.Image, error)
	EnsureImage(ctx context.Context, image vm.Image) error
	RemoveWarmImages(ctx context.Context, imageReference string) error
	PruneImages(ctx context.Context, policies []vm.Image, now time.Time, maximumIdle time.Duration) error
	PruneKernels(usedKernelSHA256s []string, now time.Time, maximumIdle time.Duration) error
}

// VirtualMachineKernels lists the kernels of local VMs, which must stay.
type VirtualMachineKernels interface {
	KernelSHA256s(ctx context.Context) ([]string, error)
}

// SnapshotStore prunes local snapshot staging.
type SnapshotStore interface {
	PruneStagedSnapshots(ctx context.Context, now time.Time, maximumIdle time.Duration) error
}

// MemorySnapshotBuilder creates local warm boot artifacts.
type MemorySnapshotBuilder interface {
	EnsureMemorySnapshot(ctx context.Context, image vm.Image) error
}

// ImageConfig controls image reconciliation.
type ImageConfig struct {
	// Telemetry counts passes and failures. It is required.
	Telemetry *telemetry.Registry
	// Logger receives image reconciliation errors.
	Logger              *slog.Logger
	OperationTimeout    time.Duration
	ImageMaximumIdle    time.Duration
	SnapshotMaximumIdle time.Duration
}

// ImageReconciler maintains controller-selected images on one host.
type ImageReconciler struct {
	passScheduler

	imageStore            ImageStore
	snapshotStore         SnapshotStore
	builder               MemorySnapshotBuilder
	virtualMachineKernels VirtualMachineKernels
	operationTimeout      time.Duration
	imageMaximumIdle      time.Duration
	snapshotMaximumIdle   time.Duration
	logger                *slog.Logger
}

// NewImageReconciler returns an image reconciler that runs at interval.
func NewImageReconciler(
	imageStore ImageStore,
	snapshotStore SnapshotStore,
	builder MemorySnapshotBuilder,
	virtualMachineKernels VirtualMachineKernels,
	interval time.Duration,
	configuration ImageConfig,
) *ImageReconciler {
	if configuration.OperationTimeout <= 0 {
		configuration.OperationTimeout = defaultImageReconcileTimeout
	}
	if configuration.ImageMaximumIdle <= 0 {
		configuration.ImageMaximumIdle = defaultImageMaximumIdle
	}
	if configuration.SnapshotMaximumIdle <= 0 {
		configuration.SnapshotMaximumIdle = defaultSnapshotMaximumIdle
	}
	if configuration.Logger == nil {
		configuration.Logger = slog.Default()
	}

	return &ImageReconciler{
		passScheduler:         newPassScheduler("image", interval, configuration.Telemetry),
		imageStore:            imageStore,
		snapshotStore:         snapshotStore,
		builder:               builder,
		virtualMachineKernels: virtualMachineKernels,
		operationTimeout:      configuration.OperationTimeout,
		imageMaximumIdle:      configuration.ImageMaximumIdle,
		snapshotMaximumIdle:   configuration.SnapshotMaximumIdle,
		logger:                configuration.Logger,
	}
}

// Run maintains images until ctx is canceled.
func (r *ImageReconciler) Run(ctx context.Context) {
	r.run(ctx, r.reconcileAll)
}

// reconcileAll caches every image the controller selects, imageWorkers at a
// time, then prunes the rest. A wake during the pass cancels each running image
// that the latest policy no longer caches.
func (r *ImageReconciler) reconcileAll(ctx context.Context) {
	started := make(map[string]bool)
	running := make(map[string]context.CancelFunc)
	finished := make(chan string)
	woken := false
	for {
		if len(running) < imageWorkers {
			if image, found := r.nextImage(ctx, started); found {
				started[image.Name] = true
				running[image.Name] = r.startWorker(ctx, image, finished)
				continue
			}
		}
		if len(running) == 0 {
			break
		}

		select {
		case name := <-finished:
			delete(running, name)
		case <-r.wake:
			woken = true
			r.cancelDropped(ctx, running)
		}
	}
	// A started image is not retried in this pass, so a policy change to it
	// needs the next pass.
	if woken {
		r.Wake()
	}

	r.pruneLocalArtifacts(ctx)
}

// startWorker caches one image in its own goroutine and reports its name on
// finished. The returned function cancels the work.
func (r *ImageReconciler) startWorker(ctx context.Context, image vm.Image, finished chan<- string) context.CancelFunc {
	workerContext, cancel := context.WithCancel(ctx)
	go func() {
		defer cancel()
		r.reconcileImage(workerContext, image)
		finished <- image.Name
	}()
	return cancel
}

// cancelDropped cancels each running image that the latest policy does not
// cache. Cancellation removes an unfinished import or warm build.
func (r *ImageReconciler) cancelDropped(ctx context.Context, running map[string]context.CancelFunc) {
	policies, err := r.loadPolicies(ctx)
	if err != nil {
		r.logFailure(ctx, "load policies", err)
		return
	}

	for name, cancel := range running {
		if !slices.ContainsFunc(policies, func(image vm.Image) bool { return image.Name == name && image.CacheImage }) {
			cancel()
		}
	}
}

// nextImage returns the first cached image that the pass has not started. It
// reads the latest policies, so an image added during the pass joins it and an
// image dropped while it waits does not start.
func (r *ImageReconciler) nextImage(ctx context.Context, started map[string]bool) (vm.Image, bool) {
	if ctx.Err() != nil {
		return vm.Image{}, false
	}
	policies, err := r.loadPolicies(ctx)
	if err != nil {
		r.logFailure(ctx, "load policies", err)
		return vm.Image{}, false
	}

	for _, image := range policies {
		if image.CacheImage && !started[image.Name] {
			return image, true
		}
	}
	return vm.Image{}, false
}

func (r *ImageReconciler) loadPolicies(ctx context.Context) ([]vm.Image, error) {
	listContext, cancel := context.WithTimeout(ctx, r.operationTimeout)
	defer cancel()
	return r.imageStore.ImagePolicies(listContext)
}

// reconcileImage caches one image and builds its warm artifact when requested.
// An image without a memory snapshot request loses its warm artifacts.
func (r *ImageReconciler) reconcileImage(ctx context.Context, image vm.Image) {
	operationContext, cancel := context.WithTimeout(ctx, r.operationTimeout)
	defer cancel()

	if err := r.imageStore.EnsureImage(operationContext, image); err != nil {
		r.logFailure(ctx, "cache image "+image.Name, err)
		return
	}

	if image.MemorySnapshot {
		if err := r.builder.EnsureMemorySnapshot(operationContext, image); err != nil {
			r.logFailure(ctx, "warm image "+image.Name, err)
		}
		return
	}

	// A warm disk with a VM disk cloned from it stays until that VM is gone.
	err := r.imageStore.RemoveWarmImages(operationContext, image.Name)
	if err != nil && !errors.Is(err, storage.ErrInUse) {
		r.logFailure(ctx, "remove warm image "+image.Name, err)
	}
}

// pruneLocalArtifacts removes images, kernels, and staging that nothing keeps.
// One timestamp covers all, and each artifact type uses its own idle window.
func (r *ImageReconciler) pruneLocalArtifacts(ctx context.Context) {
	policies, err := r.loadPolicies(ctx)
	if err != nil {
		r.logFailure(ctx, "load policies", err)
		return
	}

	pruneContext, cancelPrune := context.WithTimeout(ctx, r.operationTimeout)
	defer cancelPrune()

	now := time.Now()
	if err := r.imageStore.PruneImages(pruneContext, policies, now, r.imageMaximumIdle); err != nil {
		r.logFailure(ctx, "prune images", err)
	}
	if pruneContext.Err() == nil {
		if err := r.pruneKernels(pruneContext, now); err != nil {
			r.logFailure(ctx, "prune kernels", err)
		}
	}
	if pruneContext.Err() == nil {
		if err := r.snapshotStore.PruneStagedSnapshots(pruneContext, now, r.snapshotMaximumIdle); err != nil {
			r.logFailure(ctx, "prune staged snapshots", err)
		}
	}
}

// pruneKernels removes idle kernels that no local VM boots from.
func (r *ImageReconciler) pruneKernels(ctx context.Context, now time.Time) error {
	kernels, err := r.virtualMachineKernels.KernelSHA256s(ctx)
	if err != nil {
		return err
	}
	return r.imageStore.PruneKernels(kernels, now, r.imageMaximumIdle)
}

// logFailure reports an error unless ctx ended, because a canceled pass fails
// every operation still in flight and those errors say nothing about the host.
func (r *ImageReconciler) logFailure(ctx context.Context, operation string, err error) {
	if ctx.Err() != nil {
		return
	}

	r.countFailure()
	r.logger.Error("image reconciliation failed", "operation", operation, "error", err)
}
