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
	if err := os.MkdirAll(imageStore.imageDirectory("ubuntu"), 0o755); err != nil {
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
	existingDatasets []string
	failRecvCall     int
	failSnapshot     bool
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

	script := fmt.Sprintf(`#!/bin/sh
echo "$*" >> %q
STATE_DIR=%q
RECV_DIR=%q
COUNT_FILE=%q
FAIL_RECV_CALL=%d
FAIL_SNAPSHOT=%d

key() {
	printf '%%s' "$1" | tr '/' '_'
}

case "$1" in
list)
	if [ -f "$STATE_DIR/$(key "$2")" ]; then
		exit 0
	fi
	echo "cannot open '$2': dataset does not exist" >&2
	exit 1
	;;
recv)
	dataset="$2"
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
	exit 0
	;;
destroy)
	dataset="$2"
	if [ "$2" = "-r" ]; then
		dataset="$3"
	fi
	if [ -f "$STATE_DIR/$(key "$dataset")" ]; then
		rm -f "$STATE_DIR/$(key "$dataset")"
		exit 0
	fi
	echo "cannot open '$dataset': dataset does not exist" >&2
	exit 1
	;;
esac
`, logFile, stateDir, recvDir, countFile, options.failRecvCall, failSnapshotValue)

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
		existingDatasets: []string{"metal/images/ubuntu"},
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
	recvIndex := slices.Index(commands, "recv metal/images/ubuntu-zfs")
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
		"recv metal/images/ubuntu-diff",
		"recv metal/images/ubuntu-diff",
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
		name         string
		zfsOptions   statefulZFSOptions
		parentDigest string
		childDigest  string
		childBody    []byte
		wantErr      error
	}{
		{
			name:         "bad parent digest",
			parentDigest: strings.Repeat("0", 64),
			childDigest:  sha256Hex(childStream),
			childBody:    compressedChild,
			wantErr:      ErrImageIntegrity,
		},
		{
			name:         "bad child digest",
			parentDigest: sha256Hex(parentStream),
			childDigest:  strings.Repeat("0", 64),
			childBody:    compressedChild,
			wantErr:      ErrImageIntegrity,
		},
		{
			name:         "wrong parent rejected by zfs recv",
			zfsOptions:   statefulZFSOptions{failRecvCall: 2},
			parentDigest: sha256Hex(parentStream),
			childDigest:  sha256Hex(childStream),
			childBody:    compressedChild,
		},
		{
			name:         "interrupted receive truncated stream",
			parentDigest: sha256Hex(parentStream),
			childDigest:  sha256Hex(childStream),
			childBody:    compressedChild[:len(compressedChild)/2],
		},
		{
			name:         "snapshot failure destroys received dataset",
			zfsOptions:   statefulZFSOptions{failSnapshot: true},
			parentDigest: sha256Hex(parentStream),
			childDigest:  sha256Hex(childStream),
			childBody:    compressedChild,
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
			if !slices.Contains(commands, "destroy -r metal/images/broken") {
				t.Fatalf("target dataset was not destroyed: commands = %v", commands)
			}
			if slices.Contains(commands, "destroy -r metal/images/other-image") {
				t.Fatalf("sibling dataset destroy was attempted: commands = %v", commands)
			}
			if !testCase.zfsOptions.failSnapshot && slices.Contains(commands, "snapshot metal/images/broken@ready") {
				t.Fatalf("snapshot ran despite earlier failure: commands = %v", commands)
			}
		})
	}
}
