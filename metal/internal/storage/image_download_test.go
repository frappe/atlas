package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

func TestDownloadVerifiesDigestAndRedactsURL(t *testing.T) {
	content := []byte("verified image")
	digest := sha256.Sum256(content)
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		_, _ = response.Write(content)
	}))
	defer server.Close()

	destination := &temporaryFileDestination{directory: t.TempDir()}
	if err := downloadOnce(context.Background(), server.Client(), []string{server.URL + "?signature=secret"}, hex.EncodeToString(digest[:]), destination, false); err != nil {
		t.Fatal(err)
	}

	destination = &temporaryFileDestination{directory: t.TempDir()}
	if err := downloadOnce(context.Background(), server.Client(), []string{server.URL + "?signature=secret"}, strings.Repeat("0", 64), destination, false); !errors.Is(err, ErrImageIntegrity) {
		t.Fatalf("error = %v, want ErrImageIntegrity", err)
	}
	if got := redactURL(server.URL + "?signature=secret"); strings.Contains(got, "secret") {
		t.Fatalf("redacted URL = %q", got)
	}
}

func TestDownloadDoesNotRetryPermanentFailure(t *testing.T) {
	requestCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		requestCount++
		response.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	err := download(context.Background(), server.Client(), server.URL, strings.Repeat("0", 64), &temporaryFileDestination{directory: t.TempDir()})
	if err == nil {
		t.Fatal("download succeeded")
	}
	if requestCount != 1 {
		t.Fatalf("request count = %d, want 1", requestCount)
	}
}

func TestImageHTTPClientHasTimeout(t *testing.T) {
	if timeout := newImageHTTPClient(slog.Default()).Timeout; timeout <= 0 {
		t.Fatalf("timeout = %s, want a positive duration", timeout)
	}
}

// countingDestination counts the writes a download makes.
type countingDestination struct {
	writes  int
	content bytes.Buffer
}

func (destination *countingDestination) open(context.Context, int64) (io.Writer, error) {
	return destination, nil
}

func (destination *countingDestination) Write(data []byte) (int, error) {
	destination.writes++
	return destination.content.Write(data)
}

func (destination *countingDestination) commit() error { return nil }
func (destination *countingDestination) discard()      {}

func serveArtifact(t *testing.T, body []byte) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = response.Write(body)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestDownloadWritesInFullBuffers(t *testing.T) {
	content := bytes.Repeat([]byte{1}, 4<<20)
	digest := sha256.Sum256(content)
	server := serveArtifact(t, content)

	destination := &countingDestination{}
	if err := downloadOnce(t.Context(), server.Client(), []string{server.URL}, hex.EncodeToString(digest[:]), destination, false); err != nil {
		t.Fatal(err)
	}
	if destination.writes != 4 {
		t.Fatalf("writes = %d for 4 MiB, want 4", destination.writes)
	}
}

func TestDownloadDecodesAZstdArtifactWithItsContentSize(t *testing.T) {
	content := bytes.Repeat([]byte("atlas"), 1000)
	digest := sha256.Sum256(content)
	encoder, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	server := serveArtifact(t, encoder.EncodeAll(content, nil))

	destination := &countingDestination{}
	if err := downloadOnce(t.Context(), server.Client(), []string{server.URL}, hex.EncodeToString(digest[:]), destination, false); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(destination.content.Bytes(), content) {
		t.Fatal("decoded content does not match")
	}
}

func TestSparseVolumeWriterSkipsZeroChunks(t *testing.T) {
	file, err := os.Create(filepath.Join(t.TempDir(), "volume"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.Write(bytes.Repeat([]byte{0xff}, 8)); err != nil {
		t.Fatal(err)
	}

	writer := &SparseWriter{File: file}
	if _, err := writer.Write(make([]byte, 4)); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}

	stored, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, append(bytes.Repeat([]byte{0xff}, 4), "data"...)) {
		t.Fatalf("stored = %v", stored)
	}
}

func TestImageVolumeHoldsTheImageExactly(t *testing.T) {
	for sizeBytes, wantMiB := range map[int64]int64{
		4 << 20:       4,
		4<<20 + 1:     5,
		5<<20 - 1:     5,
		25600<<20 + 1: 25601,
	} {
		if got := imageVolumeSizeMiB(sizeBytes); got != wantMiB {
			t.Errorf("imageVolumeSizeMiB(%d) = %d, want %d", sizeBytes, got, wantMiB)
		}
	}
}

// encodeStreamingZstd produces a zstd frame without FrameContentSize (HasFCS == false).
func encodeStreamingZstd(t *testing.T, content []byte) []byte {
	t.Helper()
	var compressed bytes.Buffer
	encoder, err := zstd.NewWriter(&compressed, zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	half := len(content) / 2
	if half == 0 {
		half = len(content)
	}
	if _, err := encoder.Write(content[:half]); err != nil {
		t.Fatal(err)
	}
	// Flushing before Close forces the frame header out before total size is known.
	if err := encoder.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := encoder.Write(content[half:]); err != nil {
		t.Fatal(err)
	}
	if err := encoder.Close(); err != nil {
		t.Fatal(err)
	}
	var header zstd.Header
	if err := header.Decode(compressed.Bytes()); err != nil {
		t.Fatalf("decode zstd header: %v", err)
	}
	if header.HasFCS {
		t.Fatal("streaming zstd fixture unexpectedly includes FrameContentSize")
	}
	return compressed.Bytes()
}

func installFakeZFSCommand(t *testing.T, script string) {
	t.Helper()
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "zfs"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", directory+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func readProcessID(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("parse pid %q: %v", string(data), err)
	}
	return pid
}

func assertProcessReaped(t *testing.T, pid int) {
	t.Helper()
	// kill(pid, 0) still returns nil for an unreaped zombie; ESRCH confirms reaping.
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("process %d still present (possible zombie): err = %v", pid, err)
	}
}

func TestDownloadFixedSizeStillRejectsZstdWithoutContentSize(t *testing.T) {
	content := bytes.Repeat([]byte("raw-disk-block"), 256)
	digest := sha256.Sum256(content)
	server := serveArtifact(t, encodeStreamingZstd(t, content))

	err := downloadOnce(t.Context(), server.Client(), []string{server.URL}, hex.EncodeToString(digest[:]), &countingDestination{}, false)
	if !errors.Is(err, ErrImageIntegrity) {
		t.Fatalf("error = %v, want ErrImageIntegrity", err)
	}
}

func TestDownloadStreamRejectsEmptyUnknownLengthStream(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		// Flushing headers with no body sends chunked encoding (Content-Length == -1).
		response.WriteHeader(http.StatusOK)
		if flusher, ok := response.(http.Flusher); ok {
			flusher.Flush()
		}
	}))
	defer server.Close()

	emptyDigest := sha256.Sum256(nil)
	err := downloadOnce(t.Context(), server.Client(), []string{server.URL}, hex.EncodeToString(emptyDigest[:]), &countingDestination{}, true)
	if !errors.Is(err, ErrImageIntegrity) {
		t.Fatalf("error = %v, want ErrImageIntegrity", err)
	}
}

func TestZFSRecvDestinationStreamsZstdWithoutContentSize(t *testing.T) {
	directory := t.TempDir()
	logFile := filepath.Join(directory, "commands.log")
	captureFile := filepath.Join(directory, "received.bin")
	installFakeZFSCommand(t, `#!/bin/sh
echo "$*" >> `+strconv.Quote(logFile)+`
if [ "$1" = "recv" ]; then
	exec cat > `+strconv.Quote(captureFile)+`
fi
`)

	content := bytes.Repeat([]byte("zfs-send-stream-data"), 512)
	digest := sha256.Sum256(content)
	server := serveArtifact(t, encodeStreamingZstd(t, content))

	destination := &zfsRecvDestination{dataset: "metal/images/stream-ok", destroyOnDiscard: true}
	if err := downloadStream(t.Context(), server.Client(), server.URL+"?signature=secret", hex.EncodeToString(digest[:]), destination); err != nil {
		t.Fatalf("downloadStream failed: %v", err)
	}

	commands := commandLog(t, logFile)
	if !slices.Equal(commands, []string{"recv metal/images/stream-ok"}) {
		t.Fatalf("commands = %v, want [recv metal/images/stream-ok]", commands)
	}
	received, err := os.ReadFile(captureFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(received, content) {
		t.Fatalf("received %d bytes, want %d matching bytes", len(received), len(content))
	}
}

func TestZFSRecvDestinationDigestMismatchDestroysDatasetAndRedactsURL(t *testing.T) {
	directory := t.TempDir()
	logFile := filepath.Join(directory, "commands.log")
	pidFile := filepath.Join(directory, "recv.pid")
	installFakeZFSCommand(t, `#!/bin/sh
echo "$*" >> `+strconv.Quote(logFile)+`
if [ "$1" = "recv" ]; then
	echo $$ > `+strconv.Quote(pidFile)+`
	exec cat > /dev/null
fi
`)

	// Exceed the kernel pipe buffer so fake zfs recv must start draining stdin
	// (after writing logFile and pidFile) before copyInFullBuffers returns.
	content := bytes.Repeat([]byte("zfs-stream-payload"), 16384)
	server := serveArtifact(t, encodeStreamingZstd(t, content))

	destination := &zfsRecvDestination{dataset: "metal/images/bad-digest", destroyOnDiscard: true}
	err := downloadStream(t.Context(), server.Client(), server.URL+"?signature=topsecret", strings.Repeat("0", 64), destination)
	if !errors.Is(err, ErrImageIntegrity) {
		t.Fatalf("error = %v, want ErrImageIntegrity", err)
	}
	if strings.Contains(err.Error(), "topsecret") {
		t.Fatalf("error leaked signed URL query: %v", err)
	}

	commands := commandLog(t, logFile)
	want := []string{"recv metal/images/bad-digest", "destroy -r metal/images/bad-digest"}
	if !slices.Equal(commands, want) {
		t.Fatalf("commands = %v, want %v", commands, want)
	}
	assertProcessReaped(t, readProcessID(t, pidFile))
}

func TestZFSRecvDestinationNonZeroExitFailsWithoutRetryAndReapsChild(t *testing.T) {
	directory := t.TempDir()
	logFile := filepath.Join(directory, "commands.log")
	pidFile := filepath.Join(directory, "recv.pid")
	installFakeZFSCommand(t, `#!/bin/sh
echo "$*" >> `+strconv.Quote(logFile)+`
if [ "$1" = "recv" ]; then
	echo $$ > `+strconv.Quote(pidFile)+`
	echo "cannot receive incremental stream: wrong parent" >&2
	exit 1
fi
`)

	content := bytes.Repeat([]byte("zfs-stream-payload"), 256)
	digest := sha256.Sum256(content)
	compressed := encodeStreamingZstd(t, content)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		response.Header().Set("Content-Length", strconv.Itoa(len(compressed)))
		_, _ = response.Write(compressed)
	}))
	defer server.Close()

	destination := &zfsRecvDestination{dataset: "metal/images/recv-fail", destroyOnDiscard: true}
	err := downloadStream(t.Context(), server.Client(), server.URL+"?signature=topsecret", hex.EncodeToString(digest[:]), destination)
	if err == nil {
		t.Fatal("downloadStream unexpectedly succeeded")
	}
	if !strings.Contains(err.Error(), "wrong parent") {
		t.Fatalf("error = %v, want stderr message", err)
	}
	if strings.Contains(err.Error(), "topsecret") {
		t.Fatalf("error leaked signed URL query: %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d, want 1 (non-zero zfs recv must not retry)", requests.Load())
	}

	commands := commandLog(t, logFile)
	want := []string{"recv metal/images/recv-fail", "destroy -r metal/images/recv-fail"}
	if !slices.Equal(commands, want) {
		t.Fatalf("commands = %v, want %v", commands, want)
	}
	assertProcessReaped(t, readProcessID(t, pidFile))
}

func TestZFSRecvDestinationContextCancellationKillsAndReapsChild(t *testing.T) {
	directory := t.TempDir()
	logFile := filepath.Join(directory, "commands.log")
	pidFile := filepath.Join(directory, "recv.pid")
	startedFile := filepath.Join(directory, "started")
	installFakeZFSCommand(t, `#!/bin/sh
echo "$*" >> `+strconv.Quote(logFile)+`
if [ "$1" = "recv" ]; then
	echo $$ > `+strconv.Quote(pidFile)+`
	touch `+strconv.Quote(startedFile)+`
	exec sleep 30
fi
`)

	content := bytes.Repeat([]byte("zfs-stream-cancel"), 256)
	digest := sha256.Sum256(content)
	compressed := encodeStreamingZstd(t, content)

	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.WriteHeader(http.StatusOK)
		_, _ = response.Write(compressed[:zstd.HeaderMaxSize])
		if flusher, ok := response.(http.Flusher); ok {
			flusher.Flush()
		}
		<-request.Context().Done()
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(startedFile); err == nil {
				cancel()
				return
			}
			select {
			case <-done:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
		cancel()
	}()

	destination := &zfsRecvDestination{dataset: "metal/images/canceled", destroyOnDiscard: true}
	err := downloadStream(ctx, server.Client(), server.URL+"?signature=topsecret", hex.EncodeToString(digest[:]), destination)
	close(done)
	<-watcherDone
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if strings.Contains(err.Error(), "topsecret") {
		t.Fatalf("error leaked signed URL query: %v", err)
	}

	commands := commandLog(t, logFile)
	want := []string{"recv metal/images/canceled", "destroy -r metal/images/canceled"}
	if !slices.Equal(commands, want) {
		t.Fatalf("commands = %v, want %v", commands, want)
	}
	assertProcessReaped(t, readProcessID(t, pidFile))
}

func TestZFSRecvDestinationPreOpenRetryDoesNotDestroyParentDataset(t *testing.T) {
	directory := t.TempDir()
	logFile := filepath.Join(directory, "commands.log")
	installFakeZFSCommand(t, `#!/bin/sh
echo "$*" >> `+strconv.Quote(logFile)+`
if [ "$1" = "recv" ]; then
	exec cat > /dev/null
fi
`)

	content := bytes.Repeat([]byte("differential-child"), 256)
	digest := sha256.Sum256(content)
	compressed := encodeStreamingZstd(t, content)

	var attempt atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if attempt.Add(1) == 1 {
			response.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		response.Header().Set("Content-Length", strconv.Itoa(len(compressed)))
		_, _ = response.Write(compressed)
	}))
	defer server.Close()

	destination := &zfsRecvDestination{dataset: "metal/images/diff-retry", destroyOnDiscard: true}
	err := downloadOnce(t.Context(), server.Client(), []string{server.URL}, hex.EncodeToString(digest[:]), destination, true)
	if !errors.Is(err, errRetryableDownload) {
		t.Fatalf("first attempt error = %v, want errRetryableDownload", err)
	}
	destination.discard()
	if _, statErr := os.Stat(logFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("pre-open discard unexpectedly ran zfs: %v", statErr)
	}

	if err := downloadOnce(t.Context(), server.Client(), []string{server.URL}, hex.EncodeToString(digest[:]), destination, true); err != nil {
		t.Fatalf("second attempt failed: %v", err)
	}
	commands := commandLog(t, logFile)
	if !slices.Equal(commands, []string{"recv metal/images/diff-retry"}) {
		t.Fatalf("commands = %v, want [recv metal/images/diff-retry]", commands)
	}
}

func TestLimitedBufferCapsOutput(t *testing.T) {
	limited := &limitedBuffer{limit: maxCommandStderrBytes}
	payload := bytes.Repeat([]byte("x"), maxCommandStderrBytes*2)
	written, err := limited.Write(payload)
	if err != nil || written != len(payload) {
		t.Fatalf("Write() = (%d, %v), want (%d, nil)", written, err, len(payload))
	}
	if len(limited.String()) != maxCommandStderrBytes {
		t.Fatalf("captured %d bytes, want %d", len(limited.String()), maxCommandStderrBytes)
	}
}

func TestZFSRecvDestinationDoesNotRetryAfterOpenOnRetryableError(t *testing.T) {
	directory := t.TempDir()
	logFile := filepath.Join(directory, "commands.log")
	pidFile := filepath.Join(directory, "recv.pid")

	installFakeZFSCommand(t, `#!/bin/sh
echo "$*" >> `+strconv.Quote(logFile)+`
if [ "$1" = "recv" ]; then
	echo $$ > `+strconv.Quote(pidFile)+`
	exec cat >/dev/null
fi
`)

	raw := make([]byte, 128<<10)
	for index := range raw {
		raw[index] = byte(index*31 + index/7)
	}
	compressed := encodeStreamingZstd(t, raw)
	var part1Requests, part2Requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/part1":
			part1Requests.Add(1)
			_, _ = response.Write(compressed[:len(compressed)/2])
		case "/part2":
			part2Requests.Add(1)
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				if data, err := os.ReadFile(pidFile); err == nil && strings.TrimSpace(string(data)) != "" {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			response.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()

	destination := &zfsRecvDestination{dataset: "metal/images/diff-dirty", destroyOnDiscard: false}
	err := downloadArtifact(
		t.Context(),
		server.Client(),
		[]string{server.URL + "/part1", server.URL + "/part2"},
		strings.Repeat("a", 64),
		destination,
		true,
	)
	if err == nil {
		t.Fatal("download succeeded despite retryable mid-stream failure")
	}
	if part1Requests.Load() != 1 || part2Requests.Load() != 1 {
		t.Fatalf("requests = (%d, %d), want (1, 1): must not retry after zfs recv opens", part1Requests.Load(), part2Requests.Load())
	}
	assertProcessReaped(t, readProcessID(t, pidFile))
	if commands := commandLog(t, logFile); len(commands) != 1 || commands[0] != "recv metal/images/diff-dirty" {
		t.Fatalf("commands = %v, want single recv without retry or parent destroy", commands)
	}
}
