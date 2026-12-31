package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/frappe/atlas/metal/internal/telemetry"
	"github.com/frappe/atlas/metal/internal/vm"
)

func TestEnsureImageRejectsDifferentContentForReference(t *testing.T) {
	imageStore := NewStores(t.Context(), "metal", t.TempDir(), nil, telemetry.NewRegistry(nil)).Images
	original := imageManifest{RootfsSHA256: strings.Repeat("a", 64), KernelSHA256: strings.Repeat("b", 64), Architecture: runtime.GOARCH}
	if err := imageStore.saveImageManifest("ubuntu", original); err != nil {
		t.Fatal(err)
	}

	err := imageStore.ensureImage(context.Background(), "ubuntu", vm.Image{
		RootfsURL:    "https://images.example/rootfs?signature=secret",
		RootfsSHA256: strings.Repeat("c", 64),
		KernelURL:    "https://images.example/kernel?signature=secret",
		KernelSHA256: original.KernelSHA256,
		Architecture: runtime.GOARCH,
	})
	if !errors.Is(err, ErrImageConflict) {
		t.Fatalf("error = %v, want ErrImageConflict", err)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatal("error contains a signed URL query value")
	}
}

func TestEnsureImageRemovesAnIncompleteImport(t *testing.T) {
	logFile := fakeZFS(t, "", "none")
	imageStore := NewStores(t.Context(), "metal", t.TempDir(), nil, telemetry.NewRegistry(nil)).Images
	if err := imageStore.saveImportIntent("ubuntu"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imageStore.manifestFile("ubuntu")+".tmp", []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := imageStore.ensureImage(t.Context(), "ubuntu", vm.Image{
		RootfsURL:    "https://images.example/rootfs",
		RootfsSHA256: strings.Repeat("a", 64),
		KernelURL:    "invalid",
		KernelSHA256: strings.Repeat("b", 64),
		Architecture: runtime.GOARCH,
	})
	if err == nil || errors.Is(err, ErrImageConflict) {
		t.Fatalf("error = %v, want a kernel download failure", err)
	}
	if !slices.Contains(commandLog(t, logFile), "destroy -r metal/images/ubuntu") {
		t.Fatal("incomplete base dataset was not destroyed")
	}
	if _, err := os.Stat(imageStore.imageDirectory("ubuntu")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("incomplete image directory remains: %v", err)
	}
}

func TestPruneKernelsKeepsKernelsInUse(t *testing.T) {
	imageStore := NewStores(t.Context(), "metal", t.TempDir(), nil, telemetry.NewRegistry(nil)).Images
	imageKernel, virtualMachineKernel, recentKernel, idleKernel := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64), strings.Repeat("d", 64)
	manifest := imageManifest{RootfsSHA256: strings.Repeat("e", 64), KernelSHA256: imageKernel, Architecture: runtime.GOARCH}
	if err := imageStore.saveImageManifest("ubuntu", manifest); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(imageStore.kernelsDirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, kernel := range []string{imageKernel, virtualMachineKernel, recentKernel, idleKernel} {
		if err := os.WriteFile(imageStore.kernelFile(kernel), []byte(kernel), 0o644); err != nil {
			t.Fatal(err)
		}
		if kernel != recentKernel {
			if err := os.Chtimes(imageStore.kernelFile(kernel), now, now.Add(-2*time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := imageStore.PruneKernels([]string{strings.ToUpper(virtualMachineKernel)}, now, time.Hour); err != nil {
		t.Fatal(err)
	}

	for _, kernel := range []string{imageKernel, virtualMachineKernel, recentKernel} {
		if _, err := os.Stat(imageStore.kernelFile(kernel)); err != nil {
			t.Fatalf("kernel %s was removed: %v", kernel[:1], err)
		}
	}
	if _, err := os.Stat(imageStore.kernelFile(idleKernel)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("idle kernel remains: %v", err)
	}
}

func TestStoreKernelKeepsOnlyAMatchingKernel(t *testing.T) {
	imageStore := NewStores(t.Context(), "metal", t.TempDir(), nil, telemetry.NewRegistry(nil)).Images
	kernel := []byte("vmlinux")
	digest := sha256.Sum256(kernel)
	kernelSHA256 := hex.EncodeToString(digest[:])

	if err := imageStore.StoreKernel(kernelSHA256, bytes.NewReader([]byte("other"))); !errors.Is(err, ErrImageIntegrity) {
		t.Fatalf("mismatched kernel error = %v", err)
	}
	if hasKernel, err := imageStore.HasKernel(kernelSHA256); err != nil || hasKernel {
		t.Fatalf("mismatched kernel stored: %v %v", hasKernel, err)
	}

	if err := imageStore.StoreKernel(kernelSHA256, bytes.NewReader(kernel)); err != nil {
		t.Fatal(err)
	}
	stored, err := os.ReadFile(imageStore.kernelFile(kernelSHA256))
	if err != nil || !bytes.Equal(stored, kernel) {
		t.Fatalf("stored kernel = %q, %v", stored, err)
	}
}

type statefulZFSOptions struct {
	existingDatasets  []string
	failRecvCall      int
	failSnapshot      bool
	datasetType       string
	failSnapshotCheck bool
	dependentClones   []string
	failDestroyFile   string
}

type statefulZFSFixture struct {
	logFile  string
	stateDir string
	recvDir  string
}

func (fixture statefulZFSFixture) datasetExists(dataset string) bool {
	_, err := os.Stat(filepath.Join(fixture.stateDir, strings.ReplaceAll(dataset, "/", "_")))
	return err == nil
}

func (fixture statefulZFSFixture) receivedPayload(t *testing.T, callNumber int) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(fixture.recvDir, fmt.Sprintf("recv-%d", callNumber)))
	if err != nil {
		t.Fatalf("read received payload %d: %v", callNumber, err)
	}
	return data
}

func installStatefulFakeZFS(t *testing.T, options statefulZFSOptions) statefulZFSFixture {
	t.Helper()
	directory := t.TempDir()
	logFile := filepath.Join(directory, "commands.log")
	stateDir := filepath.Join(directory, "datasets")
	recvDir := filepath.Join(directory, "recv")
	countFile := filepath.Join(directory, "recv.count")
	for _, path := range []string{stateDir, recvDir} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, dataset := range options.existingDatasets {
		marker := filepath.Join(stateDir, strings.ReplaceAll(dataset, "/", "_"))
		if err := os.WriteFile(marker, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	failSnapshotValue := 0
	if options.failSnapshot {
		failSnapshotValue = 1
	}
	failSnapshotCheckValue := 0
	if options.failSnapshotCheck {
		failSnapshotCheckValue = 1
	}
	datasetType := options.datasetType
	if datasetType == "" {
		datasetType = "volume"
	}
	for _, cloned := range options.dependentClones {
		marker := filepath.Join(stateDir, "clone_"+strings.ReplaceAll(cloned, "/", "_"))
		if err := os.WriteFile(marker, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	script := fmt.Sprintf(`#!/bin/sh
echo "$*" >> %q
STATE_DIR=%q
RECV_DIR=%q
COUNT_FILE=%q
FAIL_RECV_CALL=%d
FAIL_SNAPSHOT=%d
FAIL_SNAPSHOT_CHECK=%d
DATASET_TYPE=%q
FAIL_DESTROY_FILE=%q

key() {
	printf '%%s' "$1" | tr '/' '_'
}

case "$1" in
list)
	target=""
	is_snapshot=0
	for arg in "$@"; do
		if [ "$arg" = "snapshot" ]; then
			is_snapshot=1
		fi
		target="$arg"
	done
	if [ "$is_snapshot" -eq 1 ] && [ "$FAIL_SNAPSHOT_CHECK" -eq 1 ]; then
		echo "cannot open '$target': permission denied" >&2
		exit 1
	fi
	if [ -f "$STATE_DIR/$(key "$target")" ]; then
		exit 0
	fi
	echo "cannot open '$target': dataset does not exist" >&2
	exit 1
	;;
get)
	target=""
	for arg in "$@"; do
		target="$arg"
	done
	if [ ! -f "$STATE_DIR/$(key "$target")" ]; then
		echo "cannot open '$target': dataset does not exist" >&2
		exit 1
	fi
	echo "$DATASET_TYPE"
	exit 0
	;;
recv)
	dataset="$2"
	if [ "$2" = "-u" ]; then
		dataset="$3"
	fi
	count=0
	if [ -f "$COUNT_FILE" ]; then
		count=$(cat "$COUNT_FILE")
	fi
	count=$((count + 1))
	echo "$count" > "$COUNT_FILE"
	touch "$STATE_DIR/$(key "$dataset")"
	if [ "$FAIL_RECV_CALL" -eq "$count" ]; then
		echo "cannot receive incremental stream: most recent snapshot does not match" >&2
		exit 1
	fi
	exec cat > "$RECV_DIR/recv-$count"
	;;
snapshot)
	if [ "$FAIL_SNAPSHOT" -eq 1 ]; then
		echo "cannot create snapshot '$2': simulated failure" >&2
		exit 1
	fi
	dataset="${2%%@*}"
	if [ ! -f "$STATE_DIR/$(key "$dataset")" ]; then
		echo "cannot open '$dataset': dataset does not exist" >&2
		exit 1
	fi
	touch "$STATE_DIR/$(key "$2")"
	exit 0
	;;
destroy)
	dataset="$2"
	recursive=0
	if [ "$2" = "-r" ]; then
		recursive=1
		dataset="$3"
	fi
	if [ -n "$FAIL_DESTROY_FILE" ] && [ -f "$FAIL_DESTROY_FILE" ]; then
		echo "cannot destroy '$dataset': dataset is busy" >&2
		exit 1
	fi
	if [ -f "$STATE_DIR/clone_$(key "$dataset")" ]; then
		echo "cannot destroy '$dataset': filesystem has dependent clones" >&2
		exit 1
	fi
	if [ -f "$STATE_DIR/$(key "$dataset")" ]; then
		rm -f "$STATE_DIR/$(key "$dataset")"
		if [ "$recursive" -eq 1 ]; then
			rm -f "$STATE_DIR/$(key "$dataset")@"*
		fi
		exit 0
	fi
	echo "cannot open '$dataset': dataset does not exist" >&2
	exit 1
	;;
esac
`, logFile, stateDir, recvDir, countFile, options.failRecvCall, failSnapshotValue, failSnapshotCheckValue, datasetType, options.failDestroyFile)

	if err := os.WriteFile(filepath.Join(directory, "zfs"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", directory+string(os.PathListSeparator)+os.Getenv("PATH"))
	return statefulZFSFixture{logFile: logFile, stateDir: stateDir, recvDir: recvDir}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestEnsureImageRawCacheHitWithLegacyAndExplicitFormat(t *testing.T) {
	fixture := installStatefulFakeZFS(t, statefulZFSOptions{
		existingDatasets: []string{"metal/images/ubuntu", "metal/images/ubuntu@ready"},
	})
	imageStore := NewStores(t.Context(), "metal", t.TempDir(), nil, telemetry.NewRegistry(nil)).Images
	kernel := []byte("vmlinux-raw")
	kernelSHA := sha256Hex(kernel)
	rootfsSHA := strings.Repeat("a", 64)
	if err := imageStore.StoreKernel(kernelSHA, bytes.NewReader(kernel)); err != nil {
		t.Fatal(err)
	}
	// Write a legacy manifest without the "format" field.
	legacyManifest := imageManifest{RootfsSHA256: rootfsSHA, KernelSHA256: kernelSHA, Architecture: runtime.GOARCH}
	if err := imageStore.saveImageManifest("ubuntu", legacyManifest); err != nil {
		t.Fatal(err)
	}

	for _, format := range []string{"", vm.ImageFormatRaw} {
		err := imageStore.ensureImage(t.Context(), "ubuntu", vm.Image{
			Format:       format,
			RootfsURL:    "https://unused.example/rootfs",
			RootfsSHA256: rootfsSHA,
			KernelURL:    "https://unused.example/kernel",
			KernelSHA256: kernelSHA,
			Architecture: runtime.GOARCH,
		})
		if err != nil {
			t.Fatalf("format %q failed cache hit: %v", format, err)
		}
	}

	// Verify a stored manifest with explicit "format": "raw" normalizes to "" on load.
	rawManifestJSON := fmt.Sprintf(`{"format":"raw","rootfs_sha256":%q,"kernel_sha256":%q,"architecture":%q}`, rootfsSHA, kernelSHA, runtime.GOARCH)
	if err := os.WriteFile(imageStore.manifestFile("ubuntu"), []byte(rawManifestJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, found, err := imageStore.loadImageManifest("ubuntu")
	if err != nil || !found {
		t.Fatalf("loadImageManifest = (%+v, %v, %v)", loaded, found, err)
	}
	if loaded.Format != "" {
		t.Fatalf("loaded.Format = %q, want empty string", loaded.Format)
	}
	for _, cmd := range commandLog(t, fixture.logFile) {
		if strings.HasPrefix(cmd, "recv ") || strings.HasPrefix(cmd, "create ") || strings.HasPrefix(cmd, "snapshot ") {
			t.Fatalf("unexpected mutating zfs command on cache hit: %q", cmd)
		}
	}
}

func TestEnsureImageFullZFSStreamImportAndCacheHit(t *testing.T) {
	fixture := installStatefulFakeZFS(t, statefulZFSOptions{})
	imageStore := NewStores(t.Context(), "metal", t.TempDir(), nil, telemetry.NewRegistry(nil)).Images

	kernel := []byte("vmlinux-zfs-full")
	stream := bytes.Repeat([]byte("full-zfs-stream-block"), 256)
	compressedStream := encodeStreamingZstd(t, stream)

	var streamRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/kernel":
			response.Header().Set("Content-Length", strconv.Itoa(len(kernel)))
			_, _ = response.Write(kernel)
		case "/rootfs":
			streamRequests.Add(1)
			response.Header().Set("Content-Length", strconv.Itoa(len(compressedStream)))
			_, _ = response.Write(compressedStream)
		default:
			response.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	imageStore.httpClient = server.Client()

	image := vm.Image{
		Name:         "ubuntu-zfs",
		Format:       vm.ImageFormatZFSStream,
		RootfsURL:    server.URL + "/rootfs?signature=secret",
		RootfsSHA256: sha256Hex(stream),
		KernelURL:    server.URL + "/kernel?signature=secret",
		KernelSHA256: sha256Hex(kernel),
		Architecture: runtime.GOARCH,
	}

	if err := imageStore.ensureImage(t.Context(), image.Name, image); err != nil {
		t.Fatalf("first ensureImage failed: %v", err)
	}
	if !bytes.Equal(fixture.receivedPayload(t, 1), stream) {
		t.Fatal("received stream bytes do not match decoded full ZFS stream")
	}
	manifest, found, err := imageStore.loadImageManifest(image.Name)
	if err != nil || !found {
		t.Fatalf("loadImageManifest = (%+v, %v, %v)", manifest, found, err)
	}
	if manifest.Format != vm.ImageFormatZFSStream || manifest.BaseRootfsSHA256 != "" || manifest.RootfsSHA256 != image.RootfsSHA256 {
		t.Fatalf("manifest = %+v", manifest)
	}

	commands := commandLog(t, fixture.logFile)
	recvIndex := slices.Index(commands, "recv -u metal/images/ubuntu-zfs")
	snapshotIndex := slices.Index(commands, "snapshot metal/images/ubuntu-zfs@ready")
	if recvIndex < 0 || snapshotIndex < 0 || recvIndex >= snapshotIndex {
		t.Fatalf("commands = %v, want recv before snapshot without -F", commands)
	}

	// Second call must hit cache without re-downloading or re-importing.
	if err := imageStore.ensureImage(t.Context(), image.Name, image); err != nil {
		t.Fatalf("second ensureImage failed: %v", err)
	}
	if streamRequests.Load() != 1 {
		t.Fatalf("stream requests = %d, want 1", streamRequests.Load())
	}
}

func TestEnsureImageDifferentialZFSStreamImport(t *testing.T) {
	fixture := installStatefulFakeZFS(t, statefulZFSOptions{})
	imageStore := NewStores(t.Context(), "metal", t.TempDir(), nil, telemetry.NewRegistry(nil)).Images

	kernel := []byte("vmlinux-zfs-diff")
	parentStream := bytes.Repeat([]byte("parent-zfs-stream"), 256)
	childStream := bytes.Repeat([]byte("child-diff-stream"), 256)
	compressedParent := encodeStreamingZstd(t, parentStream)
	compressedChild := encodeStreamingZstd(t, childStream)

	var parentRequests, childRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/kernel":
			response.Header().Set("Content-Length", strconv.Itoa(len(kernel)))
			_, _ = response.Write(kernel)
		case "/parent":
			parentRequests.Add(1)
			response.Header().Set("Content-Length", strconv.Itoa(len(compressedParent)))
			_, _ = response.Write(compressedParent)
		case "/child":
			childRequests.Add(1)
			response.Header().Set("Content-Length", strconv.Itoa(len(compressedChild)))
			_, _ = response.Write(compressedChild)
		default:
			response.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	imageStore.httpClient = server.Client()

	image := vm.Image{
		Name:             "ubuntu-diff",
		Format:           vm.ImageFormatZFSStream,
		BaseRootfsURL:    server.URL + "/parent?signature=secret",
		BaseRootfsSHA256: strings.ToUpper(sha256Hex(parentStream)),
		RootfsURL:        server.URL + "/child?signature=secret",
		RootfsSHA256:     sha256Hex(childStream),
		KernelURL:        server.URL + "/kernel?signature=secret",
		KernelSHA256:     sha256Hex(kernel),
		Architecture:     runtime.GOARCH,
	}

	if err := imageStore.ensureImage(t.Context(), image.Name, image); err != nil {
		t.Fatalf("ensureImage failed: %v", err)
	}
	if !bytes.Equal(fixture.receivedPayload(t, 1), parentStream) {
		t.Fatal("first zfs recv did not receive parent stream")
	}
	if !bytes.Equal(fixture.receivedPayload(t, 2), childStream) {
		t.Fatal("second zfs recv did not receive child stream")
	}

	var mutatingCommands []string
	for _, cmd := range commandLog(t, fixture.logFile) {
		if strings.HasPrefix(cmd, "recv ") || strings.HasPrefix(cmd, "snapshot ") || strings.HasPrefix(cmd, "destroy ") {
			mutatingCommands = append(mutatingCommands, cmd)
		}
	}
	want := []string{
		"recv -u metal/images/ubuntu-diff",
		"recv -u metal/images/ubuntu-diff",
		"snapshot metal/images/ubuntu-diff@ready",
	}
	if !slices.Equal(mutatingCommands, want) {
		t.Fatalf("mutating commands = %v, want %v", mutatingCommands, want)
	}

	manifest, found, err := imageStore.loadImageManifest(image.Name)
	if err != nil || !found {
		t.Fatalf("loadImageManifest = (%+v, %v, %v)", manifest, found, err)
	}
	if manifest.Format != vm.ImageFormatZFSStream ||
		manifest.BaseRootfsSHA256 != sha256Hex(parentStream) ||
		manifest.RootfsSHA256 != sha256Hex(childStream) {
		t.Fatalf("manifest = %+v", manifest)
	}

	// Second call is a cache hit.
	if err := imageStore.ensureImage(t.Context(), image.Name, image); err != nil {
		t.Fatalf("cached ensureImage failed: %v", err)
	}
	if parentRequests.Load() != 1 || childRequests.Load() != 1 {
		t.Fatalf("requests = (parent %d, child %d), want (1, 1)", parentRequests.Load(), childRequests.Load())
	}
}

func TestEnsureImageCacheIsolationConflicts(t *testing.T) {
	rootfsA := strings.Repeat("a", 64)
	rootfsB := strings.Repeat("b", 64)
	baseA := strings.Repeat("c", 64)
	baseB := strings.Repeat("d", 64)
	kernelSHA := strings.Repeat("e", 64)

	cases := []struct {
		name   string
		stored imageManifest
		image  vm.Image
	}{
		{
			name:   "raw stored vs zfs-stream requested",
			stored: imageManifest{RootfsSHA256: rootfsA, KernelSHA256: kernelSHA, Architecture: runtime.GOARCH},
			image: vm.Image{
				Format:       vm.ImageFormatZFSStream,
				RootfsURL:    "https://images.example/rootfs",
				RootfsSHA256: rootfsA,
				KernelURL:    "https://images.example/kernel",
				KernelSHA256: kernelSHA,
				Architecture: runtime.GOARCH,
			},
		},
		{
			name:   "zfs-stream stored vs raw requested",
			stored: imageManifest{Format: vm.ImageFormatZFSStream, RootfsSHA256: rootfsA, KernelSHA256: kernelSHA, Architecture: runtime.GOARCH},
			image: vm.Image{
				Format:       vm.ImageFormatRaw,
				RootfsURL:    "https://images.example/rootfs",
				RootfsSHA256: rootfsA,
				KernelURL:    "https://images.example/kernel",
				KernelSHA256: kernelSHA,
				Architecture: runtime.GOARCH,
			},
		},
		{
			name:   "different BaseRootfsSHA256",
			stored: imageManifest{Format: vm.ImageFormatZFSStream, RootfsSHA256: rootfsA, BaseRootfsSHA256: baseA, KernelSHA256: kernelSHA, Architecture: runtime.GOARCH},
			image: vm.Image{
				Format:           vm.ImageFormatZFSStream,
				BaseRootfsURL:    "https://images.example/parent",
				BaseRootfsSHA256: baseB,
				RootfsURL:        "https://images.example/child",
				RootfsSHA256:     rootfsA,
				KernelURL:        "https://images.example/kernel",
				KernelSHA256:     kernelSHA,
				Architecture:     runtime.GOARCH,
			},
		},
		{
			name:   "different RootfsSHA256",
			stored: imageManifest{Format: vm.ImageFormatZFSStream, RootfsSHA256: rootfsA, BaseRootfsSHA256: baseA, KernelSHA256: kernelSHA, Architecture: runtime.GOARCH},
			image: vm.Image{
				Format:           vm.ImageFormatZFSStream,
				BaseRootfsURL:    "https://images.example/parent",
				BaseRootfsSHA256: baseA,
				RootfsURL:        "https://images.example/child",
				RootfsSHA256:     rootfsB,
				KernelURL:        "https://images.example/kernel",
				KernelSHA256:     kernelSHA,
				Architecture:     runtime.GOARCH,
			},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			imageStore := NewStores(t.Context(), "metal", t.TempDir(), nil, telemetry.NewRegistry(nil)).Images
			if err := imageStore.saveImageManifest("app", testCase.stored); err != nil {
				t.Fatal(err)
			}
			err := imageStore.ensureImage(t.Context(), "app", testCase.image)
			if !errors.Is(err, ErrImageConflict) {
				t.Fatalf("error = %v, want ErrImageConflict", err)
			}
		})
	}
}

func TestManifestForImageValidation(t *testing.T) {
	validDigest := strings.Repeat("a", 64)
	baseImage := vm.Image{
		RootfsURL:    "https://images.example/rootfs",
		RootfsSHA256: validDigest,
		KernelURL:    "https://images.example/kernel",
		KernelSHA256: validDigest,
		Architecture: runtime.GOARCH,
	}

	invalidCases := []struct {
		name   string
		mutate func(*vm.Image)
	}{
		{"unknown format", func(image *vm.Image) { image.Format = "qcow2" }},
		{"raw with base URL", func(image *vm.Image) { image.BaseRootfsURL = "https://images.example/base" }},
		{"raw with base digest", func(image *vm.Image) { image.Format = vm.ImageFormatRaw; image.BaseRootfsSHA256 = validDigest }},
		{"zfs-stream with base URL only", func(image *vm.Image) {
			image.Format = vm.ImageFormatZFSStream
			image.BaseRootfsURL = "https://images.example/base"
		}},
		{"zfs-stream with base digest only", func(image *vm.Image) {
			image.Format = vm.ImageFormatZFSStream
			image.BaseRootfsSHA256 = validDigest
		}},
		{"zfs-stream with invalid base digest", func(image *vm.Image) {
			image.Format = vm.ImageFormatZFSStream
			image.BaseRootfsURL = "https://images.example/base"
			image.BaseRootfsSHA256 = "not-a-sha256"
		}},
	}

	for _, testCase := range invalidCases {
		t.Run(testCase.name, func(t *testing.T) {
			image := baseImage
			testCase.mutate(&image)
			if _, err := manifestForImage(image); !errors.Is(err, ErrImageIntegrity) {
				t.Fatalf("manifestForImage error = %v, want ErrImageIntegrity", err)
			}
		})
	}
}

func TestEnsureImageZFSStreamFailureCleansOnlyTargetDataset(t *testing.T) {
	kernel := []byte("vmlinux-fail-test")
	parentStream := bytes.Repeat([]byte("parent-stream-bytes"), 256)
	childStream := bytes.Repeat([]byte("child-stream-bytes"), 256)
	compressedParent := encodeStreamingZstd(t, parentStream)
	compressedChild := encodeStreamingZstd(t, childStream)

	cases := []struct {
		name          string
		zfsOptions    statefulZFSOptions
		parentDigest  string
		childDigest   string
		childBody     []byte
		wantErr       error
		wantRecvCount int
	}{
		{
			name:          "bad parent digest starts zero receivers",
			parentDigest:  strings.Repeat("0", 64),
			childDigest:   sha256Hex(childStream),
			childBody:     compressedChild,
			wantErr:       ErrImageIntegrity,
			wantRecvCount: 0,
		},
		{
			name:          "bad child digest starts only verified parent receiver",
			parentDigest:  sha256Hex(parentStream),
			childDigest:   strings.Repeat("0", 64),
			childBody:     compressedChild,
			wantErr:       ErrImageIntegrity,
			wantRecvCount: 1,
		},
		{
			name:          "wrong parent rejected by zfs recv",
			zfsOptions:    statefulZFSOptions{failRecvCall: 2},
			parentDigest:  sha256Hex(parentStream),
			childDigest:   sha256Hex(childStream),
			childBody:     compressedChild,
			wantRecvCount: 2,
		},
		{
			name:          "interrupted receive truncated stream",
			parentDigest:  sha256Hex(parentStream),
			childDigest:   sha256Hex(childStream),
			childBody:     compressedChild[:len(compressedChild)/2],
			wantRecvCount: 1,
		},
		{
			name:          "unexpected non-volume dataset rejected before snapshot",
			zfsOptions:    statefulZFSOptions{datasetType: "filesystem"},
			parentDigest:  sha256Hex(parentStream),
			childDigest:   sha256Hex(childStream),
			childBody:     compressedChild,
			wantErr:       ErrImageIntegrity,
			wantRecvCount: 2,
		},
		{
			name:          "snapshot failure destroys received dataset",
			zfsOptions:    statefulZFSOptions{failSnapshot: true},
			parentDigest:  sha256Hex(parentStream),
			childDigest:   sha256Hex(childStream),
			childBody:     compressedChild,
			wantRecvCount: 2,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			options := testCase.zfsOptions
			options.existingDatasets = append(options.existingDatasets, "metal/images/other-image")
			fixture := installStatefulFakeZFS(t, options)
			imageStore := NewStores(t.Context(), "metal", t.TempDir(), nil, telemetry.NewRegistry(nil)).Images

			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case "/kernel":
					response.Header().Set("Content-Length", strconv.Itoa(len(kernel)))
					_, _ = response.Write(kernel)
				case "/parent":
					response.Header().Set("Content-Length", strconv.Itoa(len(compressedParent)))
					_, _ = response.Write(compressedParent)
				case "/child":
					response.Header().Set("Content-Length", strconv.Itoa(len(testCase.childBody)))
					_, _ = response.Write(testCase.childBody)
				default:
					response.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			imageStore.httpClient = server.Client()

			err := imageStore.ensureImage(t.Context(), "broken", vm.Image{
				Name:             "broken",
				Format:           vm.ImageFormatZFSStream,
				BaseRootfsURL:    server.URL + "/parent?signature=secret",
				BaseRootfsSHA256: testCase.parentDigest,
				RootfsURL:        server.URL + "/child?signature=secret",
				RootfsSHA256:     testCase.childDigest,
				KernelURL:        server.URL + "/kernel?signature=secret",
				KernelSHA256:     sha256Hex(kernel),
				Architecture:     runtime.GOARCH,
			})
			if err == nil {
				t.Fatal("ensureImage unexpectedly succeeded")
			}
			if testCase.wantErr != nil && !errors.Is(err, testCase.wantErr) {
				t.Fatalf("error = %v, want %v", err, testCase.wantErr)
			}
			if strings.Contains(err.Error(), "secret") {
				t.Fatalf("error leaked signed URL query: %v", err)
			}

			if fixture.datasetExists("metal/images/broken") {
				t.Fatal("partial target dataset still exists after failure")
			}
			if !fixture.datasetExists("metal/images/other-image") {
				t.Fatal("unrelated sibling image dataset was destroyed")
			}
			if _, found, loadErr := imageStore.loadImageManifest("broken"); loadErr != nil || found {
				t.Fatalf("manifest exists after failure: found=%v err=%v", found, loadErr)
			}
			commands := commandLog(t, fixture.logFile)
			recvCount := 0
			for _, cmd := range commands {
				if strings.HasPrefix(cmd, "recv ") {
					recvCount++
				}
			}
			if recvCount != testCase.wantRecvCount {
				t.Fatalf("recv count = %d, want %d (commands = %v)", recvCount, testCase.wantRecvCount, commands)
			}
			if testCase.wantRecvCount > 0 && !slices.Contains(commands, "destroy -r metal/images/broken") {
				t.Fatalf("target dataset was not destroyed: commands = %v", commands)
			}
			if slices.Contains(commands, "destroy -r metal/images/other-image") {
				t.Fatalf("sibling dataset destroy was attempted: commands = %v", commands)
			}
			if !testCase.zfsOptions.failSnapshot && slices.Contains(commands, "snapshot metal/images/broken@ready") {
				t.Fatalf("snapshot ran despite earlier failure: commands = %v", commands)
			}
			if _, statErr := os.Stat(imageStore.imageDirectory("broken")); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("failed import directory remains: %v", statErr)
			}
		})
	}
}

func TestEnsureImageRequiresReadySnapshotForCacheHit(t *testing.T) {
	kernel := []byte("vmlinux-ready-test")
	parentStream := bytes.Repeat([]byte("parent-ready-"), 256)
	childStream := bytes.Repeat([]byte("child-ready-"), 256)
	compressedParent := encodeStreamingZstd(t, parentStream)
	compressedChild := encodeStreamingZstd(t, childStream)

	newTestServer := func(t *testing.T) (*httptest.Server, *atomic.Int32) {
		t.Helper()
		var childHits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
			switch request.URL.Path {
			case "/kernel":
				_, _ = response.Write(kernel)
			case "/parent":
				_, _ = response.Write(compressedParent)
			case "/child":
				childHits.Add(1)
				_, _ = response.Write(compressedChild)
			default:
				response.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(server.Close)
		return server, &childHits
	}

	t.Run("matching manifest without ready snapshot triggers clean rebuild from full", func(t *testing.T) {
		fixture := installStatefulFakeZFS(t, statefulZFSOptions{
			existingDatasets: []string{"metal/images/stale"},
		})
		imageStore := NewStores(t.Context(), "metal", t.TempDir(), nil, telemetry.NewRegistry(nil)).Images
		server, childHits := newTestServer(t)
		imageStore.httpClient = server.Client()
		if err := imageStore.StoreKernel(sha256Hex(kernel), bytes.NewReader(kernel)); err != nil {
			t.Fatal(err)
		}
		if err := imageStore.saveImageManifest("stale", imageManifest{
			Format:           vm.ImageFormatZFSStream,
			BaseRootfsSHA256: sha256Hex(parentStream),
			RootfsSHA256:     sha256Hex(childStream),
			KernelSHA256:     sha256Hex(kernel),
			Architecture:     runtime.GOARCH,
		}); err != nil {
			t.Fatal(err)
		}

		img := vm.Image{
			Name:             "stale",
			Format:           vm.ImageFormatZFSStream,
			BaseRootfsURL:    server.URL + "/parent",
			BaseRootfsSHA256: sha256Hex(parentStream),
			RootfsURL:        server.URL + "/child",
			RootfsSHA256:     sha256Hex(childStream),
			KernelURL:        server.URL + "/kernel",
			KernelSHA256:     sha256Hex(kernel),
			Architecture:     runtime.GOARCH,
		}
		if err := imageStore.ensureImage(t.Context(), "stale", img); err != nil {
			t.Fatalf("rebuild failed: %v", err)
		}
		if childHits.Load() != 1 || !fixture.datasetExists("metal/images/stale@ready") {
			t.Fatalf("childHits = %d, @ready exists = %v", childHits.Load(), fixture.datasetExists("metal/images/stale@ready"))
		}
		// Subsequent call is a fast cache hit with zero additional downloads.
		if err := imageStore.ensureImage(t.Context(), "stale", img); err != nil {
			t.Fatalf("second ensureImage failed: %v", err)
		}
		if childHits.Load() != 1 {
			t.Fatalf("childHits after cache hit = %d, want 1", childHits.Load())
		}
	})

	t.Run("snapshot query error does not trigger destructive recovery", func(t *testing.T) {
		fixture := installStatefulFakeZFS(t, statefulZFSOptions{
			existingDatasets:  []string{"metal/images/perm"},
			failSnapshotCheck: true,
		})
		imageStore := NewStores(t.Context(), "metal", t.TempDir(), nil, telemetry.NewRegistry(nil)).Images
		if err := imageStore.saveImageManifest("perm", imageManifest{
			Format:       vm.ImageFormatZFSStream,
			RootfsSHA256: sha256Hex(childStream),
			KernelSHA256: sha256Hex(kernel),
			Architecture: runtime.GOARCH,
		}); err != nil {
			t.Fatal(err)
		}
		err := imageStore.ensureImage(t.Context(), "perm", vm.Image{
			Name:         "perm",
			Format:       vm.ImageFormatZFSStream,
			RootfsURL:    "https://unused.example/rootfs",
			RootfsSHA256: sha256Hex(childStream),
			KernelURL:    "https://unused.example/kernel",
			KernelSHA256: sha256Hex(kernel),
			Architecture: runtime.GOARCH,
		})
		if err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("err = %v, want permission denied", err)
		}
		if !fixture.datasetExists("metal/images/perm") {
			t.Fatal("dataset was destroyed on query error")
		}
	})

	t.Run("active clone blocks destructive rebuild and unrelated dataset returns conflict", func(t *testing.T) {
		fixture := installStatefulFakeZFS(t, statefulZFSOptions{
			existingDatasets: []string{"metal/images/cloned", "metal/images/unrelated"},
			dependentClones:  []string{"metal/images/cloned"},
		})
		imageStore := NewStores(t.Context(), "metal", t.TempDir(), nil, telemetry.NewRegistry(nil)).Images
		if err := imageStore.saveImageManifest("cloned", imageManifest{
			Format:       vm.ImageFormatZFSStream,
			RootfsSHA256: sha256Hex(childStream),
			KernelSHA256: sha256Hex(kernel),
			Architecture: runtime.GOARCH,
		}); err != nil {
			t.Fatal(err)
		}
		err := imageStore.ensureImage(t.Context(), "cloned", vm.Image{
			Name:         "cloned",
			Format:       vm.ImageFormatZFSStream,
			RootfsURL:    "https://unused.example/rootfs",
			RootfsSHA256: sha256Hex(childStream),
			KernelURL:    "https://unused.example/kernel",
			KernelSHA256: sha256Hex(kernel),
			Architecture: runtime.GOARCH,
		})
		if !errors.Is(err, ErrInUse) {
			t.Fatalf("cloned err = %v, want ErrInUse", err)
		}
		if !fixture.datasetExists("metal/images/cloned") {
			t.Fatal("cloned dataset was destroyed")
		}

		// Unrelated dataset with no manifest and no import intent is never destroyed.
		err = imageStore.ensureImage(t.Context(), "unrelated", vm.Image{
			Name:         "unrelated",
			Format:       vm.ImageFormatZFSStream,
			RootfsURL:    "https://unused.example/rootfs",
			RootfsSHA256: sha256Hex(childStream),
			KernelURL:    "https://unused.example/kernel",
			KernelSHA256: sha256Hex(kernel),
			Architecture: runtime.GOARCH,
		})
		if !errors.Is(err, ErrImageConflict) {
			t.Fatalf("unrelated err = %v, want ErrImageConflict", err)
		}
		if !fixture.datasetExists("metal/images/unrelated") {
			t.Fatal("unrelated dataset was destroyed")
		}
	})

	t.Run("invalid ownership metadata never destroys existing dataset", func(t *testing.T) {
		cases := []struct {
			name        string
			setup       func(t *testing.T, store *ImageStore, ref string)
			wantErr     error
			wantPruneOk bool
		}{
			{
				name: "corrupt import intent json",
				setup: func(t *testing.T, store *ImageStore, ref string) {
					if err := os.WriteFile(store.importIntentFile(ref), []byte("{corrupt"), 0o640); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name: "mismatched import intent dataset",
				setup: func(t *testing.T, store *ImageStore, ref string) {
					if err := writeJSONFile(store.importIntentFile(ref), imageImportIntent{
						ImageReference: ref,
						Dataset:        "metal/images/other",
						CreatedAt:      time.Now().UTC(),
					}, 0o640); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name: "mismatched import intent reference",
				setup: func(t *testing.T, store *ImageStore, ref string) {
					if err := writeJSONFile(store.importIntentFile(ref), imageImportIntent{
						ImageReference: "other",
						Dataset:        store.pool.baseDataset(ref),
						CreatedAt:      time.Now().UTC(),
					}, 0o640); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "bare image directory without manifest or intent",
				wantErr:     ErrImageConflict,
				wantPruneOk: true,
			},
			{
				name: "corrupt manifest json",
				setup: func(t *testing.T, store *ImageStore, ref string) {
					if err := os.WriteFile(store.manifestFile(ref), []byte("{corrupt"), 0o644); err != nil {
						t.Fatal(err)
					}
				},
			},
		}

		for _, testCase := range cases {
			t.Run(testCase.name, func(t *testing.T) {
				const ref = "existing"
				dataset := "metal/images/" + ref
				fixture := installStatefulFakeZFS(t, statefulZFSOptions{
					existingDatasets: []string{dataset},
				})
				imageStore := NewStores(t.Context(), "metal", t.TempDir(), nil, telemetry.NewRegistry(nil)).Images
				if err := os.MkdirAll(imageStore.imageDirectory(ref), 0o750); err != nil {
					t.Fatal(err)
				}
				if testCase.setup != nil {
					testCase.setup(t, imageStore, ref)
				}

				err := imageStore.ensureImage(t.Context(), ref, vm.Image{
					Name:         ref,
					Format:       vm.ImageFormatZFSStream,
					RootfsURL:    "https://unused.example/rootfs",
					RootfsSHA256: sha256Hex(childStream),
					KernelURL:    "https://unused.example/kernel",
					KernelSHA256: sha256Hex(kernel),
					Architecture: runtime.GOARCH,
				})
				if err == nil {
					t.Fatal("ensureImage unexpectedly succeeded")
				}
				if testCase.wantErr != nil && !errors.Is(err, testCase.wantErr) {
					t.Fatalf("ensureImage err = %v, want %v", err, testCase.wantErr)
				}
				if !fixture.datasetExists(dataset) {
					t.Fatal("ensureImage destroyed existing dataset")
				}

				pruneErr := imageStore.PruneImages(t.Context(), nil, time.Now().UTC().Add(7*24*time.Hour), 48*time.Hour)
				if testCase.wantPruneOk && pruneErr != nil {
					t.Fatalf("PruneImages err = %v, want nil", pruneErr)
				}
				if !testCase.wantPruneOk && pruneErr == nil {
					t.Fatal("PruneImages unexpectedly succeeded on invalid metadata")
				}
				if !fixture.datasetExists(dataset) {
					t.Fatal("PruneImages destroyed existing dataset")
				}
				if _, statErr := os.Stat(fixture.logFile); statErr == nil {
					for _, cmd := range commandLog(t, fixture.logFile) {
						if strings.HasPrefix(cmd, "destroy ") {
							t.Fatalf("unexpected destroy command %q", cmd)
						}
					}
				}
			})
		}
	})
}

func TestPruneImagesRecoversOrphanedImportsAfterRestart(t *testing.T) {
	now := time.Now().UTC()
	failDestroyFlag := filepath.Join(t.TempDir(), "fail-destroy")
	if err := os.WriteFile(failDestroyFlag, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	fixture := installStatefulFakeZFS(t, statefulZFSOptions{
		existingDatasets: []string{
			"metal/images/orphan-full",
			"metal/images/orphan-ready",
			"metal/images/orphan-ready@ready",
			"metal/images/complete",
			"metal/images/complete@ready",
			"metal/images/unrelated",
		},
		failDestroyFile: failDestroyFlag,
	})
	imagesDir := filepath.Join(t.TempDir(), "images")
	beforeRestart := NewStores(t.Context(), "metal", imagesDir, nil, telemetry.NewRegistry(nil)).Images

	// Simulate crashes after full receive (with leftover temp stream file) and after @ready before manifest.
	for _, ref := range []string{"orphan-full", "orphan-ready"} {
		if err := beforeRestart.saveImportIntent(ref); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(beforeRestart.imageDirectory("orphan-full"), "stream-leftover"), []byte("tmp"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := beforeRestart.saveImageManifest("complete", imageManifest{
		Format:       vm.ImageFormatZFSStream,
		RootfsSHA256: strings.Repeat("a", 64),
		KernelSHA256: strings.Repeat("b", 64),
		Architecture: runtime.GOARCH,
	}); err != nil {
		t.Fatal(err)
	}
	if err := beforeRestart.RecordImageUse("complete", now.Add(6*24*time.Hour)); err != nil {
		t.Fatal(err)
	}

	// Reopen a fresh store after restart; first prune hits transient destroy failure and keeps intent.
	afterRestart := NewStores(t.Context(), "metal", imagesDir, nil, telemetry.NewRegistry(nil)).Images
	future := now.Add(7 * 24 * time.Hour)
	if err := afterRestart.PruneImages(t.Context(), nil, future, 48*time.Hour); err == nil {
		t.Fatal("expected transient destroy error")
	}
	if _, err := os.Stat(afterRestart.importIntentFile("orphan-full")); err != nil {
		t.Fatalf("import-intent.json removed despite failed destroy: %v", err)
	}

	// Clear transient failure and prune again: orphaned imports are removed, complete and unrelated stay.
	if err := os.Remove(failDestroyFlag); err != nil {
		t.Fatal(err)
	}
	if err := afterRestart.PruneImages(t.Context(), nil, future, 48*time.Hour); err != nil {
		t.Fatalf("retry prune failed: %v", err)
	}
	for _, ref := range []string{"orphan-full", "orphan-ready"} {
		if fixture.datasetExists("metal/images/" + ref) {
			t.Fatalf("orphaned dataset %s still exists after prune", ref)
		}
		if _, err := os.Stat(afterRestart.imageDirectory(ref)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("orphaned directory %s still exists: %v", ref, err)
		}
	}
	if !fixture.datasetExists("metal/images/complete") || !fixture.datasetExists("metal/images/unrelated") {
		t.Fatal("complete or unrelated dataset was wrongly removed")
	}

	// Second prune makes no further mutating changes.
	commandsBefore := len(commandLog(t, fixture.logFile))
	if err := afterRestart.PruneImages(t.Context(), nil, future, 48*time.Hour); err != nil {
		t.Fatalf("second prune failed: %v", err)
	}
	if len(commandLog(t, fixture.logFile)) != commandsBefore {
		t.Fatalf("second prune issued extra commands: %v", commandLog(t, fixture.logFile)[commandsBefore:])
	}
}

func TestCloneEnsuredImageBlocksConcurrentPruneAndRefreshesLastUsed(t *testing.T) {
	kernel := []byte("vmlinux-clone-race")
	stream := bytes.Repeat([]byte("clone-race-stream-"), 128)
	manifest := imageManifest{
		Format:       vm.ImageFormatZFSStream,
		RootfsSHA256: sha256Hex(stream),
		KernelSHA256: sha256Hex(kernel),
		Architecture: runtime.GOARCH,
	}
	image := vm.Image{
		Name:         "restored",
		Format:       vm.ImageFormatZFSStream,
		RootfsURL:    "https://unused.example/rootfs",
		RootfsSHA256: manifest.RootfsSHA256,
		KernelURL:    "https://unused.example/kernel",
		KernelSHA256: manifest.KernelSHA256,
		Architecture: runtime.GOARCH,
	}

	t.Run("ensureImage refreshes stale last-used", func(t *testing.T) {
		installStatefulFakeZFS(t, statefulZFSOptions{
			existingDatasets: []string{"metal/images/restored", "metal/images/restored@ready"},
		})
		imageStore := NewStores(t.Context(), "metal", t.TempDir(), nil, telemetry.NewRegistry(nil)).Images
		if err := imageStore.StoreKernel(manifest.KernelSHA256, bytes.NewReader(kernel)); err != nil {
			t.Fatal(err)
		}
		if err := imageStore.saveImageManifest("restored", manifest); err != nil {
			t.Fatal(err)
		}
		if err := imageStore.RecordImageUse("restored", time.Now().UTC().Add(-48*time.Hour)); err != nil {
			t.Fatal(err)
		}

		if err := imageStore.ensureImage(t.Context(), "restored", image); err != nil {
			t.Fatalf("ensureImage failed: %v", err)
		}
		if err := imageStore.PruneImages(t.Context(), nil, time.Now().UTC(), time.Hour); err != nil {
			t.Fatalf("PruneImages failed: %v", err)
		}
		if _, err := os.Stat(imageStore.manifestFile("restored")); err != nil {
			t.Fatalf("recently ensured image was pruned: %v", err)
		}
	})

	t.Run("cloneEnsuredImage holds image lock until clone completes", func(t *testing.T) {
		workDir := t.TempDir()
		logFile := filepath.Join(workDir, "commands.log")
		cloneStarted := filepath.Join(workDir, "clone-started")
		releaseClone := filepath.Join(workDir, "release-clone")
		clonedFlag := filepath.Join(workDir, "cloned")
		script := fmt.Sprintf(`#!/bin/sh
set -eu
echo "$*" >> %q
case "$1" in
list) exit 0 ;;
clone)
	touch %q
	while [ ! -f %q ]; do sleep 0.01; done
	touch %q
	exit 0
	;;
destroy)
	if [ -f %q ]; then
		echo "cannot destroy: dataset has dependent clones" >&2
		exit 1
	fi
	exit 0
	;;
esac
exit 0
`, logFile, cloneStarted, releaseClone, clonedFlag, clonedFlag)
		if err := os.WriteFile(filepath.Join(workDir, "zfs"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", workDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		imageStore := NewStores(t.Context(), "metal", filepath.Join(workDir, "images"), nil, telemetry.NewRegistry(nil)).Images
		if err := imageStore.StoreKernel(manifest.KernelSHA256, bytes.NewReader(kernel)); err != nil {
			t.Fatal(err)
		}
		if err := imageStore.saveImageManifest("restored", manifest); err != nil {
			t.Fatal(err)
		}

		cloneErr := make(chan error, 1)
		go func() {
			cloneErr <- imageStore.cloneEnsuredImage(t.Context(), "restored", image, "", "metal/vms/vm-1")
		}()

		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(cloneStarted); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for zfs clone to start")
			}
			time.Sleep(10 * time.Millisecond)
		}

		pruneErr := make(chan error, 1)
		go func() {
			// Force idle window elapsed so prune would destroy immediately if unlocked.
			pruneErr <- imageStore.PruneImages(t.Context(), nil, time.Now().UTC().Add(48*time.Hour), time.Hour)
		}()
		// Give prune goroutine a moment to contend on imageLock, then release clone.
		time.Sleep(50 * time.Millisecond)
		if err := os.WriteFile(releaseClone, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		if err := <-cloneErr; err != nil {
			t.Fatalf("cloneEnsuredImage failed: %v", err)
		}
		if err := <-pruneErr; err != nil {
			t.Fatalf("PruneImages failed: %v", err)
		}

		commands := commandLog(t, logFile)
		cloneIdx := slices.Index(commands, "clone metal/images/restored@ready metal/vms/vm-1")
		destroyIdx := slices.Index(commands, "destroy -r metal/images/restored")
		if cloneIdx < 0 {
			t.Fatalf("clone command not recorded: %v", commands)
		}
		if destroyIdx >= 0 && destroyIdx < cloneIdx {
			t.Fatalf("prune destroyed image before clone finished: %v", commands)
		}
		if _, err := os.Stat(imageStore.manifestFile("restored")); err != nil {
			t.Fatalf("cloned image manifest was removed: %v", err)
		}
	})
}

func TestOrphanedStreamTempFilesAreRemoved(t *testing.T) {
	now := time.Now().UTC()
	kernel := []byte("vmlinux-temp-clean")
	stream := bytes.Repeat([]byte("temp-clean-stream-"), 64)
	manifest := imageManifest{
		Format:       vm.ImageFormatZFSStream,
		RootfsSHA256: sha256Hex(stream),
		KernelSHA256: sha256Hex(kernel),
		Architecture: runtime.GOARCH,
	}

	fixture := installStatefulFakeZFS(t, statefulZFSOptions{
		existingDatasets: []string{
			"metal/images/retained", "metal/images/retained@ready",
			"metal/images/fresh", "metal/images/fresh@ready",
			"metal/images/retry", "metal/images/retry@ready",
		},
	})
	imageStore := NewStores(t.Context(), "metal", t.TempDir(), nil, telemetry.NewRegistry(nil)).Images
	if err := imageStore.StoreKernel(manifest.KernelSHA256, bytes.NewReader(kernel)); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"retained", "fresh", "retry"} {
		if err := imageStore.saveImageManifest(ref, manifest); err != nil {
			t.Fatal(err)
		}
		if err := imageStore.RecordImageUse(ref, now); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(imageStore.imageDirectory(ref), "stream-crashed"), []byte("big"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Prune cleans leftover stream-* files even for policy-retained and non-idle images.
	policies := []vm.Image{{Name: "retained", CacheImage: true, Architecture: runtime.GOARCH}}
	if err := imageStore.PruneImages(t.Context(), policies, now, time.Hour); err != nil {
		t.Fatalf("PruneImages failed: %v", err)
	}
	for _, ref := range []string{"retained", "fresh"} {
		if _, err := os.Stat(filepath.Join(imageStore.imageDirectory(ref), "stream-crashed")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("leftover stream file remained for %s: %v", ref, err)
		}
		if !fixture.datasetExists("metal/images/" + ref) {
			t.Fatalf("dataset %s was wrongly destroyed", ref)
		}
	}

	// Re-create a leftover stream file and confirm a successful ensureImage cleans it too.
	retryTemp := filepath.Join(imageStore.imageDirectory("retry"), "stream-crashed-2")
	if err := os.WriteFile(retryTemp, []byte("big"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := imageStore.ensureImage(t.Context(), "retry", vm.Image{
		Name:         "retry",
		Format:       vm.ImageFormatZFSStream,
		RootfsURL:    "https://unused.example/rootfs",
		RootfsSHA256: manifest.RootfsSHA256,
		KernelURL:    "https://unused.example/kernel",
		KernelSHA256: manifest.KernelSHA256,
		Architecture: runtime.GOARCH,
	}); err != nil {
		t.Fatalf("ensureImage failed: %v", err)
	}
	if _, err := os.Stat(retryTemp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("leftover stream file remained after ensureImage: %v", err)
	}
}

func TestPruneImagesContinuesPastCorruptRecord(t *testing.T) {
	now := time.Now().UTC()
	fixture := installStatefulFakeZFS(t, statefulZFSOptions{
		existingDatasets: []string{"metal/images/aaa-corrupt", "metal/images/zzz-idle", "metal/images/zzz-idle@ready"},
	})
	imageStore := NewStores(t.Context(), "metal", t.TempDir(), nil, telemetry.NewRegistry(nil)).Images

	if err := os.MkdirAll(imageStore.imageDirectory("aaa-corrupt"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imageStore.importIntentFile("aaa-corrupt"), []byte("{corrupt"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := imageStore.saveImageManifest("zzz-idle", imageManifest{
		Format:       vm.ImageFormatZFSStream,
		RootfsSHA256: strings.Repeat("a", 64),
		KernelSHA256: strings.Repeat("b", 64),
		Architecture: runtime.GOARCH,
	}); err != nil {
		t.Fatal(err)
	}
	if err := imageStore.RecordImageUse("zzz-idle", now.Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}

	err := imageStore.PruneImages(t.Context(), nil, now, time.Hour)
	if err == nil {
		t.Fatal("expected error for corrupt image record")
	}
	if !fixture.datasetExists("metal/images/aaa-corrupt") {
		t.Fatal("corrupt dataset was destroyed")
	}
	if fixture.datasetExists("metal/images/zzz-idle") {
		t.Fatal("idle sibling image was blocked by corrupt record")
	}
}
