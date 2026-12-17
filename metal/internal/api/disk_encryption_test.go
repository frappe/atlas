package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/frappe/atlas/metal/internal/storage/encryption"
	"github.com/frappe/atlas/metal/internal/telemetry"
)

type fakeDiskKeystore struct {
	status    encryption.Status
	unlockErr error
	plaintext []byte
}

func (keystore *fakeDiskKeystore) Status(context.Context) (encryption.Status, error) {
	return keystore.status, nil
}

func (keystore *fakeDiskKeystore) UnlockWithEnvelope(_ context.Context, plaintext []byte) error {
	keystore.plaintext = plaintext
	return keystore.unlockErr
}

func newLockedTestServer(t *testing.T, keystore *fakeDiskKeystore, unlocked func()) http.Handler {
	t.Helper()
	server, err := NewLocked(Config{Telemetry: telemetry.NewRegistry(nil)}, keystore, unlocked)
	if err != nil {
		t.Fatal(err)
	}
	return server.Handler
}

func serveRequest(handler http.Handler, method, path, body string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(recorder, request)
	return recorder
}

func errorCode(t *testing.T, recorder *httptest.ResponseRecorder) string {
	t.Helper()
	var response errorResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode error body %q: %v", recorder.Body.String(), err)
	}
	return response.Error.Code
}

// An old Atlas reads a 503 as a failed sync, so it changes no VM state of a locked host.
func TestLockedServerRejectsSyncAndVirtualMachineRoutes(t *testing.T) {
	lockedAPI := newLockedTestServer(t, &fakeDiskKeystore{}, func() {})

	for _, route := range []struct{ method, path string }{
		{http.MethodPost, "/v1/sync"},
		{http.MethodGet, "/v1/vms/vm-1"},
		{http.MethodDelete, "/v1/vms/vm-1"},
	} {
		recorder := serveRequest(lockedAPI, route.method, route.path, "{}")
		if recorder.Code != http.StatusServiceUnavailable || errorCode(t, recorder) != "disk_locked" {
			t.Errorf("%s %s = %d %s, want 503 disk_locked", route.method, route.path, recorder.Code, recorder.Body.String())
		}
	}
	if recorder := serveRequest(lockedAPI, http.MethodGet, "/health", ""); recorder.Code != http.StatusOK {
		t.Fatalf("health = %d, want 200", recorder.Code)
	}
}

func TestLockedServerUnlocksOnceWithValidEnvelope(t *testing.T) {
	keystore := &fakeDiskKeystore{}
	unlockCount := 0
	lockedAPI := newLockedTestServer(t, keystore, func() { unlockCount++ })

	for range 2 {
		recorder := serveRequest(lockedAPI, http.MethodPost, "/v1/disk-encryption/unlock", `{"envelope":"cGxhaW50ZXh0"}`)
		if recorder.Code != http.StatusNoContent {
			t.Fatalf("unlock = %d %s, want 204", recorder.Code, recorder.Body.String())
		}
	}
	if string(keystore.plaintext) != "plaintext" {
		t.Fatalf("plaintext = %q, want the decoded envelope", keystore.plaintext)
	}
	if unlockCount != 1 {
		t.Fatalf("unlock callback ran %d times, want 1", unlockCount)
	}
}

func TestLockedServerRejectsEnvelopeOfAnotherPool(t *testing.T) {
	keystore := &fakeDiskKeystore{unlockErr: fmt.Errorf("%w: another pool", encryption.ErrInvalidEnvelope)}
	isUnlocked := false
	lockedAPI := newLockedTestServer(t, keystore, func() { isUnlocked = true })

	recorder := serveRequest(lockedAPI, http.MethodPost, "/v1/disk-encryption/unlock", `{"envelope":"cGxhaW50ZXh0"}`)
	if recorder.Code != http.StatusUnprocessableEntity || errorCode(t, recorder) != "invalid_envelope" {
		t.Fatalf("unlock = %d %s, want 422 invalid_envelope", recorder.Code, recorder.Body.String())
	}
	if isUnlocked {
		t.Fatal("a rejected envelope ended the locked server")
	}
}
