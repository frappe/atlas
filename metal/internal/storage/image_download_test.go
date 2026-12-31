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

func TestDownloadAndReceiveVerifiedStreamAcceptsZstdWithoutContentSize(t *testing.T) {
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

	tempDir := filepath.Join(directory, "work")
	verified, err := downloadVerifiedStream(t.Context(), server.Client(), server.URL+"?signature=secret", hex.EncodeToString(digest[:]), tempDir, 0)
	if err != nil {
		t.Fatalf("downloadVerifiedStream failed: %v", err)
	}
	recvErr := receiveVerifiedZFSStream(t.Context(), "metal/images/stream-ok", verified.file)
	verified.discard()
	if recvErr != nil {
		t.Fatalf("receiveVerifiedZFSStream failed: %v", recvErr)
	}

	commands := commandLog(t, logFile)
	if !slices.Equal(commands, []string{"recv -u metal/images/stream-ok"}) {
		t.Fatalf("commands = %v, want [recv -u metal/images/stream-ok]", commands)
	}
	received, err := os.ReadFile(captureFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(received, content) {
		t.Fatalf("received %d bytes, want %d matching bytes", len(received), len(content))
	}
	matches, _ := filepath.Glob(filepath.Join(tempDir, "stream-*"))
	if len(matches) != 0 {
		t.Fatalf("leftover temp stream files: %v", matches)
	}
}

func TestDownloadVerifiedStreamDigestMismatchStartsZeroReceiversAndRedactsURL(t *testing.T) {
	directory := t.TempDir()
	logFile := filepath.Join(directory, "commands.log")
	installFakeZFSCommand(t, `#!/bin/sh
echo "$*" >> `+strconv.Quote(logFile)+`
`)

	content := bytes.Repeat([]byte("zfs-stream-payload"), 16384)
	server := serveArtifact(t, encodeStreamingZstd(t, content))

	tempDir := filepath.Join(directory, "work")
	verified, err := downloadVerifiedStream(t.Context(), server.Client(), server.URL+"?signature=topsecret", strings.Repeat("0", 64), tempDir, 0)
	if verified != nil {
		verified.discard()
		t.Fatal("returned non-nil verified stream on digest mismatch")
	}
	if !errors.Is(err, ErrImageIntegrity) {
		t.Fatalf("error = %v, want ErrImageIntegrity", err)
	}
	if strings.Contains(err.Error(), "topsecret") {
		t.Fatalf("error leaked signed URL query: %v", err)
	}
	if _, statErr := os.Stat(logFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("zfs was invoked despite digest mismatch: %v", commandLog(t, logFile))
	}
	matches, _ := filepath.Glob(filepath.Join(tempDir, "stream-*"))
	if len(matches) != 0 {
		t.Fatalf("leftover temp stream files: %v", matches)
	}
}

func TestDownloadVerifiedStreamSizeLimitAndTruncationLeaveNoTempFile(t *testing.T) {
	content := bytes.Repeat([]byte("limit-check-payload-"), 2048)
	digest := sha256.Sum256(content)
	compressed := encodeStreamingZstd(t, content)

	t.Run("size limit exceeded", func(t *testing.T) {
		tempDir := t.TempDir()
		server := serveArtifact(t, compressed)
		verified, err := downloadVerifiedStream(t.Context(), server.Client(), server.URL, hex.EncodeToString(digest[:]), tempDir, 1024)
		if verified != nil {
			verified.discard()
		}
		if !errors.Is(err, ErrImageIntegrity) {
			t.Fatalf("error = %v, want ErrImageIntegrity", err)
		}
		matches, _ := filepath.Glob(filepath.Join(tempDir, "stream-*"))
		if len(matches) != 0 {
			t.Fatalf("leftover temp files: %v", matches)
		}
	})

	t.Run("truncated stream", func(t *testing.T) {
		tempDir := t.TempDir()
		server := serveArtifact(t, compressed[:len(compressed)/2])
		verified, err := downloadVerifiedStream(t.Context(), server.Client(), server.URL, hex.EncodeToString(digest[:]), tempDir, 0)
		if verified != nil {
			verified.discard()
		}
		if err == nil {
			t.Fatal("truncated stream succeeded")
		}
		matches, _ := filepath.Glob(filepath.Join(tempDir, "stream-*"))
		if len(matches) != 0 {
			t.Fatalf("leftover temp files: %v", matches)
		}
	})
}

func TestReceiveVerifiedZFSStreamNonZeroExitReapsChild(t *testing.T) {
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

	streamFile, err := os.CreateTemp(directory, "verified-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(streamFile.Name())
	defer streamFile.Close()
	if _, err := streamFile.Write([]byte("verified-stream-bytes")); err != nil {
		t.Fatal(err)
	}

	err = receiveVerifiedZFSStream(t.Context(), "metal/images/recv-fail", streamFile)
	if err == nil {
		t.Fatal("receiveVerifiedZFSStream unexpectedly succeeded")
	}
	if !strings.Contains(err.Error(), "wrong parent") {
		t.Fatalf("error = %v, want stderr message", err)
	}
	commands := commandLog(t, logFile)
	if !slices.Equal(commands, []string{"recv -u metal/images/recv-fail"}) {
		t.Fatalf("commands = %v, want [recv -u metal/images/recv-fail]", commands)
	}
	assertProcessReaped(t, readProcessID(t, pidFile))
}

func TestReceiveVerifiedZFSStreamContextCancellationKillsAndReapsChild(t *testing.T) {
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

	streamFile, err := os.CreateTemp(directory, "verified-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(streamFile.Name())
	defer streamFile.Close()
	if _, err := streamFile.Write([]byte("verified-stream-cancel")); err != nil {
		t.Fatal(err)
	}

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

	err = receiveVerifiedZFSStream(ctx, "metal/images/canceled", streamFile)
	close(done)
	<-watcherDone
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	assertProcessReaped(t, readProcessID(t, pidFile))
}

func TestDownloadVerifiedStreamPreReceiveRetrySucceeds(t *testing.T) {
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

	verified, err := downloadVerifiedStream(t.Context(), server.Client(), server.URL, hex.EncodeToString(digest[:]), t.TempDir(), 0)
	if err != nil {
		t.Fatalf("downloadVerifiedStream failed after transient 503: %v", err)
	}
	defer verified.discard()
	if attempt.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempt.Load())
	}
	got, err := io.ReadAll(verified.file)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("verified content mismatch (len=%d, err=%v)", len(got), err)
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
