package vm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/frappe/atlas/metal/internal/guestagent"
	"github.com/frappe/atlas/metal/internal/metrics"
	"github.com/frappe/atlas/metal/internal/network/traffic"

	"github.com/frappe/atlas/metal/internal/telemetry"
)

type fakeRuntime struct {
	inRescueMode   bool
	state          State
	hasSavedState  bool
	starts         int
	stops          int
	saves          int
	restores       int
	restoresPaused int
	deletes        int
	pauses         int
	resumes        int
	removes        int
	coldStarts     int
	metadata       int
	diskRefresh    int
	diskLimitMiBps int
	cpuLimit       int
	cpuLimitSets   int
	// cpuPins is each unit's CPU pin, and cpuPinWrites the VM of each pin write, in order.
	cpuPins      map[string][]int
	cpuPinWrites []string
	inspectError error
	onInspect    func()
	onRestore    func()
	restoreError error
	installError error
	// restoreFailureState is the state a failed saved-state restore leaves behind.
	restoreFailureState State
	saveError           error
	deleteError         error
	coldStartError      error
	pauseError          error
	resumeError         error
	// resumeFailureState is the state a failed resume leaves behind.
	resumeFailureState State
	pingError          error
	usage              RuntimeUsage
	usageError         error

	migrationRestores   int
	migrationDirectory  string
	metadataError       error
	diskError           error
	guestCheckError     error
	guestChecks         int
	savedDirectory      string
	savedIdentity       string
	freezes             int
	thawsAfterResume    []int
	rootFilesystemGrows int
}

func (runtime *fakeRuntime) SavedState(context.Context, RuntimeMachine) (SavedState, error) {
	if !runtime.hasSavedState {
		return SavedState{}, ErrNotFound
	}
	return SavedState{Directory: runtime.savedDirectory, Identity: runtime.savedIdentity}, nil
}

func (runtime *fakeRuntime) InstallSavedState(_ context.Context, _ RuntimeMachine, directory, identity string) error {
	if runtime.installError != nil {
		return runtime.installError
	}
	runtime.hasSavedState = true
	runtime.savedDirectory = directory
	runtime.savedIdentity = identity
	return nil
}

func (runtime *fakeRuntime) Inspect(context.Context, RuntimeMachine) (RuntimeStatus, error) {
	if runtime.onInspect != nil {
		runtime.onInspect()
	}
	return RuntimeStatus{State: runtime.state, HasSavedState: runtime.hasSavedState}, runtime.inspectError
}

func (runtime *fakeRuntime) Start(_ context.Context, machine RuntimeMachine) error {
	runtime.starts++
	runtime.state = StateRunning
	runtime.inRescueMode = machine.Specification.RescueImage != nil
	return nil
}

func (runtime *fakeRuntime) ColdStart(context.Context, RuntimeMachine) error {
	runtime.coldStarts++
	if runtime.coldStartError != nil {
		return runtime.coldStartError
	}
	runtime.state = StateRunning
	runtime.hasSavedState = false
	return nil
}

func (runtime *fakeRuntime) Stop(context.Context, RuntimeMachine) error {
	runtime.stops++
	runtime.state = StateStopped
	runtime.hasSavedState = false
	return nil
}

func (runtime *fakeRuntime) SaveAndStop(context.Context, RuntimeMachine) error {
	runtime.saves++
	if runtime.saveError != nil {
		return runtime.saveError
	}
	runtime.state = StateStopped
	runtime.hasSavedState = true
	return nil
}

func (runtime *fakeRuntime) Restore(context.Context, RuntimeMachine) error {
	runtime.restores++
	if runtime.restoreError != nil {
		if runtime.restoreFailureState != "" {
			runtime.state = runtime.restoreFailureState
		}
		return runtime.restoreError
	}
	runtime.state = StateRunning
	runtime.hasSavedState = false
	if runtime.onRestore != nil {
		runtime.onRestore()
	}
	return nil
}

func (runtime *fakeRuntime) RestorePaused(context.Context, RuntimeMachine) error {
	runtime.restoresPaused++
	if runtime.restoreError != nil {
		if runtime.restoreFailureState != "" {
			runtime.state = runtime.restoreFailureState
		}
		return runtime.restoreError
	}
	runtime.state = StatePaused
	runtime.hasSavedState = false
	return nil
}

func (runtime *fakeRuntime) RestorePausedFrom(_ context.Context, _ RuntimeMachine, directory string) error {
	runtime.migrationRestores++
	runtime.migrationDirectory = directory
	if runtime.restoreError != nil {
		return runtime.restoreError
	}
	runtime.state = StatePaused
	return nil
}

func (runtime *fakeRuntime) DeleteSavedState(context.Context, RuntimeMachine) error {
	runtime.deletes++
	if runtime.deleteError != nil {
		return runtime.deleteError
	}
	runtime.hasSavedState = false
	return nil
}

func (runtime *fakeRuntime) Pause(context.Context, RuntimeMachine) error {
	runtime.pauses++
	if runtime.pauseError != nil {
		return runtime.pauseError
	}
	runtime.state = StatePaused
	return nil
}

func (runtime *fakeRuntime) Resume(context.Context, RuntimeMachine) error {
	runtime.resumes++
	if runtime.resumeError != nil {
		if runtime.resumeFailureState != "" {
			runtime.state = runtime.resumeFailureState
		}
		return runtime.resumeError
	}
	runtime.state = StateRunning
	return nil
}

func (runtime *fakeRuntime) Remove(context.Context, RuntimeMachine) error {
	runtime.removes++
	runtime.state = StateStopped
	return nil
}

func (runtime *fakeRuntime) RefreshMetadata(context.Context, RuntimeMachine) error {
	runtime.metadata++
	return runtime.metadataError
}

func (runtime *fakeRuntime) IsInRescueMode(string) bool {
	return runtime.inRescueMode
}

func (runtime *fakeRuntime) RefreshDisk(_ context.Context, machine RuntimeMachine) error {
	runtime.diskRefresh++
	runtime.diskLimitMiBps = machine.Specification.Disk.ThroughputMiBps
	return runtime.diskError
}

func (runtime *fakeRuntime) ConnectSSH(context.Context, RuntimeMachine) (SSHSession, error) {
	return nil, nil
}

func (runtime *fakeRuntime) ResumeSSH(string, string) (SSHSession, error) {
	return nil, nil
}

func (runtime *fakeRuntime) Ping(context.Context, RuntimeMachine) error {
	return runtime.pingError
}

func (runtime *fakeRuntime) CheckMigratedGuestSSH(context.Context, RuntimeMachine) error {
	runtime.guestChecks++
	return runtime.guestCheckError
}

func (runtime *fakeRuntime) GetUsage(context.Context, RuntimeMachine) (RuntimeUsage, error) {
	return runtime.usage, runtime.usageError
}

func (runtime *fakeRuntime) GetGuestUsage(context.Context, RuntimeMachine) *guestagent.Usage {
	return nil
}

func (runtime *fakeRuntime) FreezeGuestFilesystems(context.Context, RuntimeMachine) func() {
	runtime.freezes++
	return func() { runtime.thawsAfterResume = append(runtime.thawsAfterResume, runtime.resumes) }
}

func (runtime *fakeRuntime) GrowGuestRootFilesystem(context.Context, RuntimeMachine) error {
	runtime.rootFilesystemGrows++
	return nil
}

func (runtime *fakeRuntime) CPULimit(context.Context, RuntimeMachine) (int, error) {
	return runtime.cpuLimit, nil
}

func (runtime *fakeRuntime) SetCPULimit(_ context.Context, _ RuntimeMachine, millicores int) error {
	runtime.cpuLimit = millicores
	runtime.cpuLimitSets++
	return nil
}

func (runtime *fakeRuntime) CPUPin(_ context.Context, identifier string) ([]int, error) {
	return runtime.cpuPins[identifier], nil
}

func (runtime *fakeRuntime) SetCPUPin(_ context.Context, identifier string, cpus []int) error {
	if runtime.cpuPins == nil {
		runtime.cpuPins = map[string][]int{}
	}
	runtime.cpuPins[identifier] = cpus
	runtime.cpuPinWrites = append(runtime.cpuPinWrites, identifier)
	return nil
}

type fakeNetwork struct {
	ensures     int
	releases    int
	lastEnsure  NetworkRequest
	lastRelease NetworkReleaseRequest
}

func (network *fakeNetwork) Ensure(_ context.Context, request NetworkRequest) (NetworkInterface, error) {
	network.ensures++
	network.lastEnsure = request
	return NetworkInterface{MACAddress: "06:00:ac:10:00:02"}, nil
}

func (network *fakeNetwork) Release(_ context.Context, request NetworkReleaseRequest) error {
	network.releases++
	network.lastRelease = request
	return nil
}

type fakeStorage struct {
	hasDisk      bool
	resizes      int
	releases     int
	releaseError error
	onDiskUsage  func()
	imports      int
	onImport     func()
	importError  error
}

func (storage *fakeStorage) HasDisk(context.Context, string) (bool, error) {
	return storage.hasDisk, nil
}

func (storage *fakeStorage) EnsureImage(context.Context, Image) error {
	storage.imports++
	if storage.onImport != nil {
		storage.onImport()
	}
	return storage.importError
}

func (storage *fakeStorage) DiskUsage(context.Context, string) (DiskUsage, error) {
	if storage.onDiskUsage != nil {
		storage.onDiskUsage()
	}
	return DiskUsage{}, nil
}

func (storage *fakeStorage) ResizeDisk(context.Context, string, int) error {
	storage.resizes++
	return nil
}

func (storage *fakeStorage) Release(context.Context, string) error {
	storage.releases++
	if storage.releaseError == nil {
		storage.hasDisk = false
	}
	return storage.releaseError
}

type fakeSnapshots struct{}

func (fakeSnapshots) Stage(context.Context, SnapshotRequest) (StagedSnapshot, error) {
	return StagedSnapshot{}, nil
}

func (fakeSnapshots) EnsureKernel(context.Context, string, string) error            { return nil }
func (fakeSnapshots) StageSleepMemory(context.Context, string, string) error        { return nil }
func (fakeSnapshots) StageSleepDisk(context.Context, SnapshotRequest, string) error { return nil }
func (fakeSnapshots) DeleteSnapshot(context.Context, string) error                  { return nil }
func (fakeSnapshots) UploadSleepMemory(context.Context, string, SleepArtifactTarget, *SleepUploadProgress) (SleepArtifact, error) {
	return SleepArtifact{}, nil
}
func (fakeSnapshots) UploadSleepDisk(context.Context, string, SleepArtifactTarget, *SleepUploadProgress) (SleepArtifact, error) {
	return SleepArtifact{}, nil
}

func (fakeSnapshots) DownloadSleepMemory(context.Context, string, []string, SleepArtifact) error {
	return nil
}

func (fakeSnapshots) RestoreSleepDisk(context.Context, string, []string, SleepArtifact) error {
	return nil
}

func newTestManager(t *testing.T) (*Manager, *fakeRuntime, *fakeNetwork, *fakeStorage) {
	t.Helper()
	runtime := &fakeRuntime{state: StateStopped}
	network := &fakeNetwork{}
	storage := &fakeStorage{hasDisk: true}
	directory := t.TempDir()
	metricsStore, err := metrics.NewStore(directory)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := NewManager(
		ManagerConfig{MachinesDirectory: directory, UserIDRange: UserIDRange{Min: 1000, Max: 1010}},
		ManagerDependencies{
			Runtime:   runtime,
			Network:   network,
			Storage:   storage,
			Snapshots: fakeSnapshots{},
			Traffic:   &traffic.Monitor{},
			Metrics:   metricsStore,
			Telemetry: telemetry.NewRegistry(nil),
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	return manager, runtime, network, storage
}

func TestNewManagerAllowsTrafficMonitoringToBeDisabled(t *testing.T) {
	_, err := NewManager(
		ManagerConfig{MachinesDirectory: t.TempDir()},
		ManagerDependencies{Runtime: &fakeRuntime{}, Network: &fakeNetwork{}, Storage: &fakeStorage{}, Snapshots: fakeSnapshots{}, Telemetry: telemetry.NewRegistry(nil)},
	)
	if err != nil {
		t.Fatal(err)
	}
}

func testSpecification() Specification {
	return Specification{
		CPUMillicores: 2000,
		MemoryMiB:     2048,
		DiskMiB:       4096,
		Image: Image{
			Name:         "image-1",
			Architecture: "amd64",
			RootfsURL:    "https://example.com/rootfs?token=first",
			RootfsSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			KernelURL:    "https://example.com/kernel?token=first",
			KernelSHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		},
		Network: NetworkConfiguration{WireGuardMeshIPv6: "fdaa::2", Routes: []Route{{Destination: "0.0.0.0/0", Via: RouteViaHost}}},
	}
}

func TestCreateFingerprintAcceptsChangedSignedURLs(t *testing.T) {
	manager, _, _, _ := newTestManager(t)
	specification := testSpecification()
	if _, err := manager.Create(context.Background(), "machine-1", specification); err != nil {
		t.Fatal(err)
	}
	specification.Image.RootfsURL = "https://example.com/rootfs?token=second"
	specification.Image.KernelURL = "https://example.com/kernel?token=second"
	if _, err := manager.Create(context.Background(), "machine-1", specification); err != nil {
		t.Fatalf("create retry failed: %v", err)
	}
	record, err := manager.store.readDesired("machine-1")
	if err != nil {
		t.Fatal(err)
	}
	if record.Generation != 1 {
		t.Fatalf("generation = %d, want 1", record.Generation)
	}
	if record.Specification.Image.RootfsURL != specification.Image.RootfsURL {
		t.Fatal("signed URL was not refreshed")
	}

	diff := testSpecification()
	diff.Image.Format = ImageFormatZFSStream
	diff.Image.BaseRootfsURL = "https://example.com/base?token=first"
	diff.Image.BaseRootfsSHA256 = strings.Repeat("c", 64)
	if _, err := manager.Create(context.Background(), "machine-2", diff); err != nil {
		t.Fatal(err)
	}
	diff.Image.BaseRootfsURL = "https://example.com/base?token=second"
	if _, err := manager.Create(context.Background(), "machine-2", diff); err != nil {
		t.Fatalf("differential create retry failed: %v", err)
	}
	diffRecord, err := manager.store.readDesired("machine-2")
	if err != nil {
		t.Fatal(err)
	}
	if diffRecord.Specification.Image.BaseRootfsURL != diff.Image.BaseRootfsURL {
		t.Fatal("base_rootfs signed URL was not refreshed")
	}
}

func TestCreateFingerprintRejectsDifferentFirstRequest(t *testing.T) {
	manager, _, _, _ := newTestManager(t)
	specification := testSpecification()
	if _, err := manager.Create(context.Background(), "machine-1", specification); err != nil {
		t.Fatal(err)
	}
	specification.MemoryMiB++
	if _, err := manager.Create(context.Background(), "machine-1", specification); !errors.Is(err, ErrConflict) {
		t.Fatalf("create error = %v, want conflict", err)
	}
}

func TestCreateFingerprintIncludesTheIdleTimeout(t *testing.T) {
	manager, _, _, _ := newTestManager(t)
	specification := testSpecification()
	if _, err := manager.Create(context.Background(), "machine-1", specification); err != nil {
		t.Fatal(err)
	}
	specification.SleepAfterIdleSeconds = 60
	if _, err := manager.Create(context.Background(), "machine-1", specification); !errors.Is(err, ErrConflict) {
		t.Fatalf("create error = %v, want conflict", err)
	}
}

func TestMutationGenerationChangesOnlyForNewValues(t *testing.T) {
	manager, _, _, _ := newTestManager(t)
	if _, err := manager.Create(context.Background(), "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	if err := manager.SetPowerState(context.Background(), "machine-1", StateStopped); err != nil {
		t.Fatal(err)
	}
	if err := manager.SetPowerState(context.Background(), "machine-1", StateStopped); err != nil {
		t.Fatal(err)
	}
	record, err := manager.store.readDesired("machine-1")
	if err != nil {
		t.Fatal(err)
	}
	if record.Generation != 2 {
		t.Fatalf("generation = %d, want 2", record.Generation)
	}
}

func TestSpecificationGenerationTracksShapeNotPower(t *testing.T) {
	manager, _, _, _ := newTestManager(t)
	if _, err := manager.Create(context.Background(), "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	base, err := manager.store.readDesired("machine-1")
	if err != nil {
		t.Fatal(err)
	}

	// Power changes leave the specification generation unchanged.
	if err := manager.SetPowerState(context.Background(), "machine-1", StateStopped); err != nil {
		t.Fatal(err)
	}
	if err := manager.SetPowerState(context.Background(), "machine-1", StateRunning); err != nil {
		t.Fatal(err)
	}
	afterPower, err := manager.store.readDesired("machine-1")
	if err != nil {
		t.Fatal(err)
	}
	if afterPower.SpecificationGeneration != base.SpecificationGeneration {
		t.Errorf("power change moved specification generation %d to %d", base.SpecificationGeneration, afterPower.SpecificationGeneration)
	}
	if afterPower.Generation == base.Generation {
		t.Error("power change did not raise the desired generation")
	}

	// A shape change raises the specification generation.
	configuration := testSpecification().Network
	configuration.PublicNetworkThroughputMiBps = 500
	if err := manager.SetNetwork(context.Background(), "machine-1", configuration); err != nil {
		t.Fatal(err)
	}
	afterShape, err := manager.store.readDesired("machine-1")
	if err != nil {
		t.Fatal(err)
	}
	if afterShape.SpecificationGeneration <= afterPower.SpecificationGeneration {
		t.Error("a network change did not raise the specification generation")
	}
}

func TestSetNetworkRejectsOversizedMetadataServiceDocument(t *testing.T) {
	manager, _, _, _ := newTestManager(t)
	specification := testSpecification()
	specification.Metadata = map[string]string{
		"large": strings.Repeat("x", MetadataServiceSizeLimitBytes-metadataServiceReserveBytes-600),
	}
	if _, err := manager.Create(context.Background(), "machine-1", specification); err != nil {
		t.Fatal(err)
	}

	network := specification.Network
	for index := range 40 {
		network.Routes = append(network.Routes, Route{
			Destination: fmt.Sprintf("2001:db8:%x::/48", index),
			Via:         RouteViaHost,
		})
	}
	if err := manager.SetNetwork(context.Background(), "machine-1", network); !errors.Is(err, ErrMetadataServiceTooLarge) {
		t.Fatalf("error = %v", err)
	}

	record, err := manager.store.readDesired("machine-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(record.Specification.Network.Routes) != len(specification.Network.Routes) {
		t.Fatal("rejected network change was saved")
	}
}

func TestIdleTimeoutDoesNotChangeSpecificationGeneration(t *testing.T) {
	manager, _, _, _ := newTestManager(t)
	if _, err := manager.Create(context.Background(), "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	before, err := manager.store.readDesired("machine-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.SetCompute(context.Background(), "machine-1", Compute{
		CPUMillicores: 2000, MemoryMiB: 2048, SleepAfterIdleSeconds: 60,
	}); err != nil {
		t.Fatal(err)
	}
	after, err := manager.store.readDesired("machine-1")
	if err != nil {
		t.Fatal(err)
	}
	if after.SpecificationGeneration != before.SpecificationGeneration || after.Generation <= before.Generation {
		t.Fatalf("before = %+v, after = %+v", before, after)
	}
}

// TestBurstSettingsChangeOnARunningVM checks that enabling, changing, and disabling
// CPU burst through SetCompute and Resize needs no stop and does not raise
// SpecificationGeneration, so memory snapshots stay valid.
func TestBurstSettingsChangeOnARunningVM(t *testing.T) {
	manager, _, _, _ := newTestManager(t)
	if _, err := manager.Create(context.Background(), "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	observed, err := manager.store.readObserved("machine-1")
	if err != nil {
		t.Fatal(err)
	}
	observed.State = StateRunning
	if err := manager.store.writeObserved("machine-1", observed); err != nil {
		t.Fatal(err)
	}
	setCompute := func(compute Compute) error { return manager.SetCompute(context.Background(), "machine-1", compute) }
	resize := func(compute Compute) error { return manager.Resize(context.Background(), "machine-1", compute, 4096) }

	for _, step := range []struct {
		name    string
		apply   func(Compute) error
		compute Compute
	}{
		{"set compute enables burst", setCompute, Compute{CPUMillicores: 2000, MemoryMiB: 2048, CPUBurst: CPUBurst{IsBurstable: true, BaselineCPUMillicores: 400, SlidingWindowMinutes: 60}}},
		{"resize changes burst", resize, Compute{CPUMillicores: 2000, MemoryMiB: 2048, CPUBurst: CPUBurst{IsBurstable: true, BaselineCPUMillicores: 800, SlidingWindowMinutes: 30}}},
		{"set compute disables burst with an idle timeout", setCompute, Compute{CPUMillicores: 2000, MemoryMiB: 2048, SleepAfterIdleSeconds: 60}},
	} {
		t.Run(step.name, func(t *testing.T) {
			before, err := manager.store.readDesired("machine-1")
			if err != nil {
				t.Fatal(err)
			}
			if err := step.apply(step.compute); err != nil {
				t.Fatal(err)
			}
			after, err := manager.store.readDesired("machine-1")
			if err != nil {
				t.Fatal(err)
			}

			if after.Specification.CPUBurst != step.compute.CPUBurst || after.Specification.SleepAfterIdleSeconds != step.compute.SleepAfterIdleSeconds {
				t.Fatalf("specification = %+v, want %+v", after.Specification, step.compute)
			}
			if after.SpecificationGeneration != before.SpecificationGeneration || after.Generation <= before.Generation {
				t.Fatalf("generations before = %d/%d, after = %d/%d", before.SpecificationGeneration, before.Generation, after.SpecificationGeneration, after.Generation)
			}
		})
	}
}

func TestSetComputeRequestsRunningState(t *testing.T) {
	manager, _, _, _ := newTestManager(t)
	if _, err := manager.Create(context.Background(), "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	if err := manager.SetPowerState(context.Background(), "machine-1", StateStopped); err != nil {
		t.Fatal(err)
	}
	if err := manager.Reconcile(context.Background(), "machine-1"); err != nil {
		t.Fatal(err)
	}
	if err := manager.SetCompute(context.Background(), "machine-1", Compute{CPUMillicores: 4000, MemoryMiB: 4096}); err != nil {
		t.Fatal(err)
	}
	record, err := manager.store.readDesired("machine-1")
	if err != nil {
		t.Fatal(err)
	}
	if record.State != StateRunning || record.Generation != 3 {
		t.Fatalf("desired record = %+v", record)
	}
}

func TestSetComputeRejectsAMissingVirtualMachine(t *testing.T) {
	manager, _, _, _ := newTestManager(t)
	if err := manager.SetCompute(context.Background(), "missing", Compute{CPUMillicores: 1000, MemoryMiB: 1}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("error = %v, want ErrNotFound", err)
	}
}

func TestSetComputeConflictsWithADestroyedVirtualMachine(t *testing.T) {
	manager, _, _, _ := newTestManager(t)
	if _, err := manager.Create(context.Background(), "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	if err := manager.Delete(context.Background(), "machine-1"); err != nil {
		t.Fatal(err)
	}
	compute := Compute{CPUMillicores: 1000, MemoryMiB: 1, SleepAfterIdleSeconds: 60}
	if err := manager.SetCompute(context.Background(), "machine-1", compute); !errors.Is(err, ErrConflict) {
		t.Fatalf("error = %v, want ErrConflict", err)
	}
}

func TestReadRejectsUnknownAndTrailingRecordData(t *testing.T) {
	for _, data := range []string{
		`{"schema_version":1,"id":"machine-1","unknown":true}`,
		`{"schema_version":1,"id":"machine-1"} {}`,
		`{"id":"machine-1"}`,
	} {
		directory := t.TempDir()
		machineDirectory := filepath.Join(directory, "machine-1")
		if err := os.MkdirAll(machineDirectory, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(machineDirectory, "config.json"), []byte(data), 0o640); err != nil {
			t.Fatal(err)
		}
		if _, err := newRecordStore(directory).readDesired("machine-1"); err == nil {
			t.Fatalf("read accepted record %s", data)
		}
	}
}

// A create or a destroy leaves a directory with one record for a short time.
// Capacity reads must not fail for the whole host in that window.
func TestListSkipsIncompleteRecords(t *testing.T) {
	manager, _, _, _ := newTestManager(t)
	for _, identifier := range []string{"machine-1", "machine-2"} {
		if _, err := manager.Create(context.Background(), identifier, testSpecification()); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(manager.store.observedPath("machine-2")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(manager.store.directory, "machine-3"), 0o700); err != nil {
		t.Fatal(err)
	}

	information, invalid, err := manager.List(context.Background())
	if err != nil {
		t.Fatalf("List = %v", err)
	}
	if len(information) != 1 || information[0].ID != "machine-1" || len(invalid) != 0 {
		t.Fatalf("information = %+v", information)
	}
}

// A corrupt record takes only its own VM out of management. Every other VM
// stays listed, and the daemon still starts.
func TestACorruptRecordAffectsOnlyItsVirtualMachine(t *testing.T) {
	manager, _, _, _ := newTestManager(t)
	for _, identifier := range []string{"machine-1", "machine-2"} {
		if _, err := manager.Create(context.Background(), identifier, testSpecification()); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(manager.store.observedPath("machine-1"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	information, invalid, err := manager.List(context.Background())
	if err != nil || len(information) != 1 || information[0].ID != "machine-2" || len(invalid) != 1 || invalid[0] != "machine-1" {
		t.Fatalf("List = %+v, %v, %v", information, invalid, err)
	}
	if _, err := NewManager(manager.configuration, ManagerDependencies{
		Runtime: &fakeRuntime{}, Network: &fakeNetwork{}, Storage: &fakeStorage{}, Snapshots: fakeSnapshots{},
		Telemetry: telemetry.NewRegistry(nil),
	}); err != nil {
		t.Fatalf("startup with a corrupt record = %v", err)
	}
}

// A desired record that cannot be read may hold a user ID, so no new VM gets one.
func TestAllocationWaitsForAnUnreadableDesiredRecord(t *testing.T) {
	manager, _, _, _ := newTestManager(t)
	if _, err := manager.Create(context.Background(), "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manager.store.desiredPath("machine-1"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := manager.Create(context.Background(), "machine-2", testSpecification()); err == nil {
		t.Fatal("a VM was created while an unreadable record could hold its user ID")
	}
}

func TestAnInvalidRecordIsNotWritten(t *testing.T) {
	manager, _, _, _ := newTestManager(t)
	if _, err := manager.Create(context.Background(), "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(manager.store.observedPath("machine-1"))
	if err != nil {
		t.Fatal(err)
	}

	if err := manager.store.writeObserved("machine-1", ObservedRecord{State: StateRunning}); err == nil {
		t.Fatal("an observed record without an update time was written")
	}
	after, err := os.ReadFile(manager.store.observedPath("machine-1"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("the stored record changed: %v", err)
	}
}

func TestAnObservedGenerationAheadOfDesiredFailsOnlyItsVirtualMachine(t *testing.T) {
	manager, _, _, _ := newTestManager(t)
	if _, err := manager.Create(context.Background(), "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	observed, err := manager.store.readObserved("machine-1")
	if err != nil {
		t.Fatal(err)
	}
	observed.Generation = 99
	if err := manager.store.writeObserved("machine-1", observed); err != nil {
		t.Fatal(err)
	}

	if _, err := manager.Information(context.Background(), "machine-1"); err == nil {
		t.Fatal("Information accepted an observed generation ahead of desired")
	}
}

func TestReconcileUsesRuntimeAndResourceDependencies(t *testing.T) {
	manager, runtime, network, storage := newTestManager(t)
	if _, err := manager.Create(context.Background(), "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	if err := manager.Reconcile(context.Background(), "machine-1"); err != nil {
		t.Fatal(err)
	}
	if runtime.starts != 1 || runtime.metadata != 1 || runtime.diskRefresh != 1 {
		t.Fatalf("runtime calls = start %d, metadata %d, disk %d", runtime.starts, runtime.metadata, runtime.diskRefresh)
	}
	if network.ensures != 1 || storage.resizes != 1 {
		t.Fatalf("resource calls = network %d, storage %d", network.ensures, storage.resizes)
	}
	observed, err := manager.store.readObserved("machine-1")
	if err != nil {
		t.Fatal(err)
	}
	if observed.Generation != 1 || observed.State != StateRunning {
		t.Fatalf("observed record = %+v", observed)
	}
}

func TestCleanupProgressSurvivesRetry(t *testing.T) {
	manager, runtime, network, storage := newTestManager(t)
	if _, err := manager.Create(context.Background(), "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	if err := manager.Delete(context.Background(), "machine-1"); err != nil {
		t.Fatal(err)
	}
	storage.releaseError = errors.New("storage unavailable")
	if err := manager.Reconcile(context.Background(), "machine-1"); err == nil {
		t.Fatal("cleanup succeeded while storage failed")
	}
	storage.releaseError = nil
	if err := manager.Reconcile(context.Background(), "machine-1"); err != nil {
		t.Fatal(err)
	}
	if runtime.removes != 1 || network.releases != 1 || storage.releases != 2 {
		t.Fatalf("cleanup calls = runtime %d, network %d, storage %d", runtime.removes, network.releases, storage.releases)
	}
	if _, err := manager.Information(context.Background(), "machine-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("information error = %v, want not found", err)
	}
}

func TestRestartIntentSurvivesManagerRecreation(t *testing.T) {
	manager, runtime, network, storage := newTestManager(t)
	if _, err := manager.Create(context.Background(), "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	if err := manager.Reconcile(context.Background(), "machine-1"); err != nil {
		t.Fatal(err)
	}
	if err := manager.RequestRestart(context.Background(), "machine-1"); err != nil {
		t.Fatal(err)
	}
	recreated, err := NewManager(manager.configuration, ManagerDependencies{
		Runtime: runtime, Network: network, Storage: storage, Snapshots: fakeSnapshots{},
		Traffic: &traffic.Monitor{}, Telemetry: telemetry.NewRegistry(nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := recreated.Reconcile(context.Background(), "machine-1"); err != nil {
		t.Fatal(err)
	}
	if runtime.stops != 1 || runtime.starts != 2 {
		t.Fatalf("restart calls = stops %d, starts %d", runtime.stops, runtime.starts)
	}
	observed, err := recreated.store.readObserved("machine-1")
	if err != nil {
		t.Fatal(err)
	}
	if observed.RestartGeneration != 1 {
		t.Fatalf("restart generation = %d, want 1", observed.RestartGeneration)
	}
}

func TestRetryKeepsTheLastErrorUntilTheOperationCompletes(t *testing.T) {
	manager, runtime, _, _ := newTestManager(t)
	if _, err := manager.Create(context.Background(), "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	runtime.inspectError = errors.New("runtime unavailable")
	if err := manager.Reconcile(context.Background(), "machine-1"); err == nil {
		t.Fatal("reconcile succeeded while inspection failed")
	}

	// The network phase of the retry succeeds before inspect runs again.
	runtime.inspectError = nil
	runtime.onInspect = func() {
		if observed, _ := manager.store.readObserved("machine-1"); observed.Error == nil {
			t.Error("the retry cleared the last error before the operation completed")
		}
	}
	if err := manager.Reconcile(context.Background(), "machine-1"); err != nil {
		t.Fatal(err)
	}
	if observed, _ := manager.store.readObserved("machine-1"); observed.Error != nil {
		t.Fatalf("completed operation kept error %+v", observed.Error)
	}
}

func TestCanceledOperationStoresNoError(t *testing.T) {
	manager, runtime, _, _ := newTestManager(t)
	if _, err := manager.Create(context.Background(), "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runtime.onInspect = func() {
		cancel()
		runtime.inspectError = errors.New("signal: terminated")
	}
	if err := manager.Reconcile(ctx, "machine-1"); err == nil {
		t.Fatal("reconcile succeeded after cancel")
	}
	if observed, _ := manager.store.readObserved("machine-1"); observed.Error != nil {
		t.Fatalf("canceled operation stored error %+v", observed.Error)
	}
}

func TestInspectFailureStoresSafeAndLocalErrors(t *testing.T) {
	manager, runtime, _, _ := newTestManager(t)
	if _, err := manager.Create(context.Background(), "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	runtime.inspectError = errors.New("socket /private/path failed")
	if err := manager.Reconcile(context.Background(), "machine-1"); err == nil {
		t.Fatal("reconcile succeeded while inspection failed")
	}
	observed, err := manager.store.readObserved("machine-1")
	if err != nil {
		t.Fatal(err)
	}
	if observed.State != StateUnknown || observed.Error == nil {
		t.Fatalf("observed record = %+v", observed)
	}
	if observed.Error.Message != "inspect operation failed" {
		t.Fatalf("safe message = %q", observed.Error.Message)
	}
	if observed.Error.LocalDetail != "socket /private/path failed" {
		t.Fatalf("local detail = %q", observed.Error.LocalDetail)
	}
	information, err := manager.Information(context.Background(), "machine-1")
	if err != nil {
		t.Fatal(err)
	}
	if information.Error == nil || information.Error.Message != observed.Error.Message {
		t.Fatalf("public error = %+v", information.Error)
	}
}

func TestCreateSnapshotThawsTheGuestAfterResume(t *testing.T) {
	manager, runtime, _, _ := newTestManager(t)
	if _, err := manager.Create(context.Background(), "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	runtime.state = StateRunning
	if _, err := manager.CreateSnapshot(context.Background(), "machine-1", SnapshotOptions{}); err != nil {
		t.Fatal(err)
	}
	if runtime.freezes != 1 || len(runtime.thawsAfterResume) != 1 || runtime.thawsAfterResume[0] != runtime.resumes {
		t.Fatalf("freezes = %d, thaws after resume = %v, resumes = %d", runtime.freezes, runtime.thawsAfterResume, runtime.resumes)
	}
}

type kernelSnapshots struct {
	fakeSnapshots
	runtime             *fakeRuntime
	pausesBeforeKernel  int
	ensuredKernelSHA256 string
}

func (snapshots *kernelSnapshots) EnsureKernel(_ context.Context, _, kernelSHA256 string) error {
	snapshots.pausesBeforeKernel = snapshots.runtime.pauses
	snapshots.ensuredKernelSHA256 = kernelSHA256
	return nil
}

func TestCreateSnapshotDownloadsTheKernelBeforeThePause(t *testing.T) {
	manager, runtime, _, _ := newTestManager(t)
	snapshots := &kernelSnapshots{runtime: runtime}
	manager.snapshots = snapshots
	if _, err := manager.Create(context.Background(), "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	runtime.state = StateRunning
	if _, err := manager.CreateSnapshot(context.Background(), "machine-1", SnapshotOptions{}); err != nil {
		t.Fatal(err)
	}
	if snapshots.ensuredKernelSHA256 != testSpecification().Image.KernelSHA256 || snapshots.pausesBeforeKernel != 0 || runtime.pauses != 1 {
		t.Fatalf("kernel = %q, pauses before kernel = %d, pauses = %d", snapshots.ensuredKernelSHA256, snapshots.pausesBeforeKernel, runtime.pauses)
	}
}

type stageErrorSnapshots struct {
	fakeSnapshots
	stageFunc func(context.Context, SnapshotRequest) (StagedSnapshot, error)
}

func (snapshots *stageErrorSnapshots) Stage(ctx context.Context, request SnapshotRequest) (StagedSnapshot, error) {
	return snapshots.stageFunc(ctx, request)
}

func TestCreateSnapshotResumeFailurePreservesBothCausesAndState(t *testing.T) {
	missingBase := errors.New("base bookmark missing")
	resumeCause := errors.New("vmm resume failed")

	manager, runtime, _, _ := newTestManager(t)
	manager.snapshots = &stageErrorSnapshots{
		stageFunc: func(_ context.Context, request SnapshotRequest) (StagedSnapshot, error) {
			if request.BaseBookmark != "" {
				return StagedSnapshot{}, missingBase
			}
			return StagedSnapshot{ID: "snap-full"}, nil
		},
	}
	if _, err := manager.Create(context.Background(), "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	runtime.state = StateRunning
	runtime.resumeError = resumeCause

	_, err := manager.CreateSnapshot(context.Background(), "machine-1", SnapshotOptions{
		Format:       ImageFormatZFSStream,
		BaseBookmark: "atlas-backup-gone",
	})
	if !errors.Is(err, ErrSnapshotResumeFailed) || !errors.Is(err, resumeCause) || !errors.Is(err, missingBase) {
		t.Fatalf("snapshot error = %v, want ErrSnapshotResumeFailed, resumeCause, and missingBase", err)
	}
	if runtime.state != StatePaused {
		t.Fatalf("runtime state = %s, want paused", runtime.state)
	}
	if runtime.freezes != 1 || len(runtime.thawsAfterResume) != 1 || runtime.thawsAfterResume[0] != runtime.resumes {
		t.Fatalf("freezes = %d, thaws after resume = %v, resumes = %d", runtime.freezes, runtime.thawsAfterResume, runtime.resumes)
	}
	observed, readErr := manager.store.readObserved("machine-1")
	if readErr != nil || observed.Error == nil {
		t.Fatalf("observed error = %+v, readErr = %v", observed.Error, readErr)
	}

	// Already paused or stopped VMs receive no unsolicited resume.
	for _, state := range []State{StatePaused, StateStopped} {
		runtime.state = state
		runtime.resumes = 0
		if _, err := manager.CreateSnapshot(context.Background(), "machine-1", SnapshotOptions{}); err != nil {
			t.Fatalf("state %s snapshot error = %v", state, err)
		}
		if runtime.resumes != 0 {
			t.Fatalf("state %s triggered %d resumes, want 0", state, runtime.resumes)
		}
	}
}

func TestCreateSnapshotRejectsUnknownRuntimeState(t *testing.T) {
	manager, runtime, _, _ := newTestManager(t)
	if _, err := manager.Create(context.Background(), "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	runtime.state = StateUnknown
	if _, err := manager.CreateSnapshot(context.Background(), "machine-1", SnapshotOptions{}); !errors.Is(err, ErrConflict) {
		t.Fatalf("snapshot error = %v, want conflict", err)
	}
	observed, err := manager.store.readObserved("machine-1")
	if err != nil {
		t.Fatal(err)
	}
	if observed.State != StateUnknown || observed.Phase != "" || observed.OperationID != "" {
		t.Fatalf("observed record = %+v", observed)
	}
}

// The runtime makes a machine directory for a temporary VM. A directory that
// stays behind holds no records, so it stops every later start and list.
func TestRunTemporaryRemovesMachineDirectory(t *testing.T) {
	manager, _, _, _ := newTestManager(t)
	identifier := "warm-529e5118abe6"
	run := func(RuntimeMachine) error {
		return os.MkdirAll(filepath.Join(manager.store.directory, identifier, "firecracker"), 0o700)
	}
	if err := manager.RunTemporary(context.Background(), identifier, testSpecification(), run); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(manager.store.directory, identifier)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("machine directory stat = %v, want not exist", err)
	}
}

// A host that stops during a temporary build keeps the directory. metald must
// still start, because a directory without a desired record is not a VM.
func TestNewManagerStartsWithLeftoverTemporaryDirectory(t *testing.T) {
	manager, _, _, _ := newTestManager(t)
	if _, err := manager.Create(context.Background(), "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	leftover := filepath.Join(manager.store.directory, "warm-529e5118abe6", "firecracker")
	if err := os.MkdirAll(leftover, 0o700); err != nil {
		t.Fatal(err)
	}

	identifiers, err := manager.store.listIDs()
	if err != nil {
		t.Fatal(err)
	}
	if len(identifiers) != 1 || identifiers[0] != "machine-1" {
		t.Fatalf("identifiers = %v", identifiers)
	}
}

func TestRunTemporaryRejectsInvalidIdentifier(t *testing.T) {
	manager, _, _, _ := newTestManager(t)
	err := manager.RunTemporary(context.Background(), "../machine-1", testSpecification(), func(RuntimeMachine) error {
		return nil
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("temporary machine error = %v, want conflict", err)
	}
}

func TestInformationStopsRetryingAPairThatStaysTorn(t *testing.T) {
	manager, _, _, _ := newTestManager(t)
	if _, err := manager.Create(context.Background(), "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(manager.store.observedPath("machine-1")); err != nil {
		t.Fatal(err)
	}

	_, err := manager.Information(context.Background(), "machine-1")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound once the retries give up, got %v", err)
	}
}

func TestInformationReadsAWholePair(t *testing.T) {
	manager, _, _, _ := newTestManager(t)
	if _, err := manager.Create(context.Background(), "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}

	information, err := manager.Information(context.Background(), "machine-1")
	if err != nil {
		t.Fatal(err)
	}
	if information.ID != "machine-1" {
		t.Fatalf("want machine-1, got %q", information.ID)
	}
}

func TestATornRemovalIsOnlyOneMissingRecord(t *testing.T) {
	if !isTornRemoval(fmt.Errorf("read: %w", ErrNotFound), nil) {
		t.Fatal("a missing desired record with an observed record present is torn")
	}
	if !isTornRemoval(nil, fmt.Errorf("read: %w", ErrNotFound)) {
		t.Fatal("a missing observed record with a desired record present is torn")
	}
	if isTornRemoval(fmt.Errorf("read: %w", ErrNotFound), fmt.Errorf("read: %w", ErrNotFound)) {
		t.Fatal("both records missing is a completed removal, not a torn read")
	}
	if isTornRemoval(errors.New("permission denied"), nil) {
		t.Fatal("an unrelated failure is not a torn read")
	}
}

func TestStartWakesASleepingVirtualMachine(t *testing.T) {
	manager, runtime, _, _ := newTestManager(t)
	specification := testSpecification()
	specification.SleepAfterIdleSeconds = 60
	if _, err := manager.Create(context.Background(), "machine-1", specification); err != nil {
		t.Fatal(err)
	}
	runtime.hasSavedState = true
	observed, err := manager.store.readObserved("machine-1")
	if err != nil {
		t.Fatal(err)
	}
	desired, err := manager.store.readDesired("machine-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.writeAppliedState(desired, &observed, StateStopped, SleepStateSleeping); err != nil {
		t.Fatal(err)
	}

	if err := manager.SetPowerState(context.Background(), "machine-1", StateRunning); err != nil {
		t.Fatal(err)
	}
	if runtime.restores != 0 {
		t.Fatal("start restored synchronously")
	}
	if err := reconcileSleeping(t.Context(), manager, "machine-1"); err != nil {
		t.Fatal(err)
	}
	if runtime.restores != 1 || runtime.state != StateRunning {
		t.Fatalf("restores = %d, state = %s, want one restore to running", runtime.restores, runtime.state)
	}
	information, err := manager.Information(context.Background(), "machine-1")
	if err != nil {
		t.Fatal(err)
	}
	if information.SleepState != SleepStateAwake {
		t.Fatalf("sleep state = %q, want awake", information.SleepState)
	}
}

func TestStartLeavesAStoppedVirtualMachineWithoutSavedStateToReconcile(t *testing.T) {
	manager, runtime, _, _ := newTestManager(t)
	specification := testSpecification()
	specification.SleepAfterIdleSeconds = 60
	if _, err := manager.Create(context.Background(), "machine-1", specification); err != nil {
		t.Fatal(err)
	}

	if err := manager.SetPowerState(context.Background(), "machine-1", StateRunning); err != nil {
		t.Fatal(err)
	}
	if runtime.restores != 0 {
		t.Fatalf("restores = %d, want 0", runtime.restores)
	}
}

func TestInformationReportsRequestedDiskSize(t *testing.T) {
	desired := DesiredRecord{Specification: Specification{DiskMiB: 25600}}
	information := informationFromRecords(desired, ObservedRecord{}, DiskUsage{SizeMiB: 30720, UsedMiB: 512})
	if information.DiskMiB != 25600 || information.DiskUsedMiB != 512 {
		t.Fatalf("disk = %d MiB, used = %d MiB", information.DiskMiB, information.DiskUsedMiB)
	}
}

func TestReconcileDoesNotStopAnAppliedStoppedVirtualMachineAgain(t *testing.T) {
	manager, runtime, _, _ := newTestManager(t)
	if _, err := manager.Create(context.Background(), "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	if err := manager.SetPowerState(context.Background(), "machine-1", StateStopped); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := manager.Reconcile(context.Background(), "machine-1"); err != nil {
			t.Fatal(err)
		}
	}
	if runtime.stops != 1 {
		t.Fatalf("stops = %d, want 1", runtime.stops)
	}
	observed, err := manager.store.readObserved("machine-1")
	if err != nil {
		t.Fatal(err)
	}
	if observed.Phase != "" || observed.OperationID != "" {
		t.Fatalf("operation = %q %q, want none in progress", observed.Phase, observed.OperationID)
	}

	// A process that runs against the desired state is stopped again.
	runtime.state = StateRunning
	if err := manager.Reconcile(context.Background(), "machine-1"); err != nil {
		t.Fatal(err)
	}
	if runtime.stops != 2 {
		t.Fatalf("stops = %d, want 2", runtime.stops)
	}

	// A process that cannot be inspected still gets the hard stop.
	runtime.inspectError = errors.New("socket unavailable")
	if err := manager.Reconcile(context.Background(), "machine-1"); err != nil {
		t.Fatal(err)
	}
	if runtime.stops != 3 {
		t.Fatalf("stops = %d, want 3", runtime.stops)
	}
}
