package reconciler

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/frappe/atlas/metal/internal/vm"

	"github.com/frappe/atlas/metal/internal/telemetry"
)

type fakeImageStore struct {
	mutex               sync.Mutex
	policies            []vm.Image
	cached              []string
	removedWarmImages   []string
	prunedImages        bool
	pruneImagesErr      error
	usedKernels         []string
	pruneKernelsErr     error
	prunedSnapshots     bool
	snapshotMaximumIdle time.Duration
	imageMaximumIdle    time.Duration
}

func (store *fakeImageStore) ImagePolicies(context.Context) ([]vm.Image, error) {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	return store.policies, nil
}

func (store *fakeImageStore) setPolicies(policies []vm.Image) {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	store.policies = policies
}

func (store *fakeImageStore) EnsureImage(_ context.Context, image vm.Image) error {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	store.cached = append(store.cached, image.Name)
	return nil
}

func (store *fakeImageStore) RemoveWarmImages(_ context.Context, imageReference string) error {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	store.removedWarmImages = append(store.removedWarmImages, imageReference)
	return nil
}

func (store *fakeImageStore) PruneImages(
	_ context.Context,
	_ []vm.Image,
	_ time.Time,
	maximumIdle time.Duration,
) error {
	store.prunedImages = true
	store.imageMaximumIdle = maximumIdle
	return store.pruneImagesErr
}

func (store *fakeImageStore) PruneKernels(usedKernelSHA256s []string, _ time.Time, _ time.Duration) error {
	store.usedKernels = usedKernelSHA256s
	return store.pruneKernelsErr
}

type fakeVirtualMachineKernels []string

func (kernels fakeVirtualMachineKernels) KernelSHA256s(context.Context) ([]string, error) {
	return kernels, nil
}

func (store *fakeImageStore) PruneStagedSnapshots(
	_ context.Context,
	_ time.Time,
	maximumIdle time.Duration,
) error {
	store.prunedSnapshots = true
	store.snapshotMaximumIdle = maximumIdle
	return nil
}

type fakeMemorySnapshotBuilder struct {
	mutex         sync.Mutex
	images        []string
	active        int
	maximumActive int
	canceled      []string
	// started and release, when set, hold each build until release closes.
	started chan string
	release chan struct{}
	// stopped, when set, receives the name of each canceled build.
	stopped chan string
}

func (builder *fakeMemorySnapshotBuilder) EnsureMemorySnapshot(
	ctx context.Context,
	image vm.Image,
) error {
	builder.mutex.Lock()
	builder.images = append(builder.images, image.Name)
	builder.active++
	builder.maximumActive = max(builder.maximumActive, builder.active)
	builder.mutex.Unlock()

	if builder.release != nil {
		builder.started <- image.Name
		select {
		case <-builder.release:
		case <-ctx.Done():
		}
	}

	builder.mutex.Lock()
	defer builder.mutex.Unlock()
	builder.active--
	if ctx.Err() != nil {
		builder.canceled = append(builder.canceled, image.Name)
		if builder.stopped != nil {
			builder.stopped <- image.Name
		}
	}
	return ctx.Err()
}

func TestImageReconcilerCachesAndWarmsDesiredImages(t *testing.T) {
	store := &fakeImageStore{policies: []vm.Image{
		{Name: "cold", CacheImage: true},
		{Name: "warm", CacheImage: true, MemorySnapshot: true},
		{Name: "on-demand"},
	}}
	builder := &fakeMemorySnapshotBuilder{}
	virtualMachineKernels := fakeVirtualMachineKernels{"kernel"}
	reconciler := NewImageReconciler(store, store, builder, virtualMachineKernels, time.Hour, ImageConfig{Telemetry: telemetry.NewRegistry(nil)})

	reconciler.reconcileAll(context.Background())

	if !slices.Equal(slices.Sorted(slices.Values(store.cached)), []string{"cold", "warm"}) {
		t.Fatalf("cached images = %v", store.cached)
	}
	if len(builder.images) != 1 || builder.images[0] != "warm" {
		t.Fatalf("warm images = %v", builder.images)
	}
	if len(store.removedWarmImages) != 1 || store.removedWarmImages[0] != "cold" {
		t.Fatalf("removed warm images = %v", store.removedWarmImages)
	}
	if !store.prunedImages {
		t.Fatal("unused images were not pruned")
	}
	if len(store.usedKernels) != 1 || store.usedKernels[0] != "kernel" {
		t.Fatalf("used kernels = %v", store.usedKernels)
	}
	if !store.prunedSnapshots {
		t.Fatal("idle snapshots were not pruned")
	}
	if store.imageMaximumIdle != time.Hour {
		t.Fatalf("image maximum idle = %s", store.imageMaximumIdle)
	}
	if store.snapshotMaximumIdle != 48*time.Hour {
		t.Fatalf("snapshot maximum idle = %s", store.snapshotMaximumIdle)
	}
}

func TestImageReconcilerLimitsWorkersAndFollowsPolicyChanges(t *testing.T) {
	warmImage := func(name string) vm.Image {
		return vm.Image{Name: name, CacheImage: true, MemorySnapshot: true}
	}
	store := &fakeImageStore{policies: []vm.Image{
		warmImage("image-1"), warmImage("image-2"), warmImage("image-3"),
		warmImage("image-4"), warmImage("image-5"), warmImage("dropped"),
	}}
	builder := &fakeMemorySnapshotBuilder{started: make(chan string, 10), release: make(chan struct{})}
	reconciler := NewImageReconciler(store, store, builder, fakeVirtualMachineKernels{}, time.Hour, ImageConfig{Telemetry: telemetry.NewRegistry(nil)})

	finished := make(chan struct{})
	go func() {
		reconciler.reconcileAll(context.Background())
		close(finished)
	}()
	for range imageWorkers {
		<-builder.started
	}
	store.setPolicies([]vm.Image{
		warmImage("image-1"), warmImage("image-2"), warmImage("image-3"),
		warmImage("image-4"), warmImage("image-5"), warmImage("added"),
	})
	close(builder.release)
	<-finished

	if builder.maximumActive != imageWorkers {
		t.Fatalf("maximum active builds = %d, want %d", builder.maximumActive, imageWorkers)
	}
	if slices.Contains(builder.images, "dropped") || !slices.Contains(builder.images, "added") {
		t.Fatalf("warm images = %v", builder.images)
	}
}

func TestImageReconcilerCancelsARunningImageThatLeavesThePolicy(t *testing.T) {
	warmImage := func(name string) vm.Image {
		return vm.Image{Name: name, CacheImage: true, MemorySnapshot: true}
	}
	store := &fakeImageStore{policies: []vm.Image{warmImage("kept"), warmImage("dropped")}}
	builder := &fakeMemorySnapshotBuilder{started: make(chan string, 10), release: make(chan struct{}), stopped: make(chan string, 10)}
	reconciler := NewImageReconciler(store, store, builder, fakeVirtualMachineKernels{}, time.Hour, ImageConfig{Telemetry: telemetry.NewRegistry(nil)})

	finished := make(chan struct{})
	go func() {
		reconciler.reconcileAll(context.Background())
		close(finished)
	}()
	<-builder.started
	<-builder.started

	store.setPolicies([]vm.Image{warmImage("kept"), warmImage("added")})
	reconciler.Wake()
	if name := <-builder.started; name != "added" {
		t.Fatalf("started %s, want added", name)
	}
	// The pass can start the added image before it handles the wake, so wait for
	// the cancel before the release lets the dropped build finish.
	select {
	case name := <-builder.stopped:
		if name != "dropped" {
			t.Fatalf("canceled %s, want dropped", name)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the wake did not cancel the dropped build")
	}
	close(builder.release)
	<-finished

	if !slices.Equal(builder.canceled, []string{"dropped"}) {
		t.Fatalf("canceled builds = %v, want dropped", builder.canceled)
	}
	// The pass used the wake, so it must request the next pass.
	select {
	case <-reconciler.wake:
	default:
		t.Fatal("a woken pass did not request the next pass")
	}
}

func TestImageReconcilerPruneContinuesAfterPhaseFailure(t *testing.T) {
	store := &fakeImageStore{
		pruneImagesErr:  errors.New("corrupt image intent"),
		pruneKernelsErr: errors.New("corrupt image manifest"),
	}
	reconciler := NewImageReconciler(
		store,
		store,
		&fakeMemorySnapshotBuilder{},
		fakeVirtualMachineKernels{"kernel-1"},
		time.Hour,
		ImageConfig{Telemetry: telemetry.NewRegistry(nil)},
	)

	reconciler.pruneLocalArtifacts(context.Background())

	if !store.prunedImages {
		t.Fatal("PruneImages did not run")
	}
	if !slices.Equal(store.usedKernels, []string{"kernel-1"}) {
		t.Fatalf("PruneKernels did not run after PruneImages error: usedKernels = %v", store.usedKernels)
	}
	if !store.prunedSnapshots {
		t.Fatal("PruneStagedSnapshots did not run after earlier prune errors")
	}
}
