//go:build linux

package rdpdr

import (
	"os"
	"testing"
	"time"
)

// pcscdSocketEnv names the socket of the private pcscd that
// scripts/pcscd-test.sh starts.
const pcscdSocketEnv = "GOPHER_RDP_PCSCD_SOCKET"

// awaitWaiters waits until n GetStatusChange calls wait on b.
func awaitWaiters(t *testing.T, b *PCSCLiteBackend, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		b.mu.Lock()
		got := len(b.waiters)
		b.mu.Unlock()
		if got == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d calls waiting after 5 s, want %d", got, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// newTestPCSCD returns a backend for the private pcscd and skips the
// test without one.
func newTestPCSCD(t *testing.T) *PCSCLiteBackend {
	t.Helper()
	socket := os.Getenv(pcscdSocketEnv)
	if socket == "" {
		t.Skip("needs a private pcscd: run scripts/pcscd-test.sh")
	}
	b, err := NewPCSCLiteBackend(socket)
	if err != nil {
		t.Fatalf("backend: %v", err)
	}
	t.Cleanup(func() {
		if err := b.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return b
}

// establishTestContext establishes a context on b.
func establishTestContext(t *testing.T, b *PCSCLiteBackend) uint32 {
	t.Helper()
	ctx, rc := b.EstablishContext(ScardScopeSystem)
	if rc != ScardSuccess {
		t.Fatalf("EstablishContext = 0x%08X", rc)
	}
	return ctx
}

// TestPCSCDContext establishes, checks and releases a context with the
// installed pcscd, which has no readers.
func TestPCSCDContext(t *testing.T) {
	b := newTestPCSCD(t)
	ctx := establishTestContext(t, b)
	if rc := b.IsValidContext(ctx); rc != ScardSuccess {
		t.Errorf("IsValidContext = 0x%08X", rc)
	}
	if readers, rc := b.ListReaders(ctx, nil); rc != ScardENoReadersAvailable {
		t.Errorf("ListReaders = %q, 0x%08X, want no readers", readers, rc)
	}
	// A zero timeout returns at once, through the same registration and
	// unregistration with pcscd as a wait.
	if _, rc := b.GetStatusChange(ctx, 0, []ScardReaderState{{Reader: pnpReader}}); rc != ScardETimeout {
		t.Errorf("GetStatusChange with no wait = 0x%08X, want SCARD_E_TIMEOUT", rc)
	}
	if rc := b.ReleaseContext(ctx); rc != ScardSuccess {
		t.Errorf("ReleaseContext = 0x%08X", rc)
	}
	if rc := b.IsValidContext(ctx); rc != ScardEInvalidHandle {
		t.Errorf("IsValidContext after release = 0x%08X", rc)
	}
}

// TestPCSCDStatusChangeTimeout checks that GetStatusChange returns
// SCARD_E_TIMEOUT once its timeout passes with no change.
func TestPCSCDStatusChangeTimeout(t *testing.T) {
	b := newTestPCSCD(t)
	ctx := establishTestContext(t, b)
	start := time.Now()
	select {
	case got := <-startStatusChange(b, ctx, 300):
		if got.rc != ScardETimeout {
			t.Errorf("GetStatusChange = 0x%08X, want SCARD_E_TIMEOUT", got.rc)
		}
		if waited := time.Since(start); waited < 300*time.Millisecond {
			t.Errorf("returned after %v, before its 300 ms timeout", waited)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("GetStatusChange with a 300 ms timeout still waiting after 5 s")
	}
}

// TestPCSCDCancel checks that Cancel ends a GetStatusChange waiting
// without a timeout with SCARD_E_CANCELLED.
func TestPCSCDCancel(t *testing.T) {
	b := newTestPCSCD(t)
	ctx := establishTestContext(t, b)
	done := startStatusChange(b, ctx, scardInfinite)
	awaitWaiters(t, b, 1)
	if rc := b.Cancel(ctx); rc != ScardSuccess {
		t.Errorf("Cancel = 0x%08X", rc)
	}
	select {
	case got := <-done:
		if got.rc != ScardECancelled {
			t.Errorf("GetStatusChange = 0x%08X, want SCARD_E_CANCELLED", got.rc)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("GetStatusChange still waiting 5 s after Cancel")
	}
}

// TestPCSCDCloseEndsWait checks that closing the backend ends a wait
// without a timeout.
func TestPCSCDCloseEndsWait(t *testing.T) {
	b := newTestPCSCD(t)
	ctx := establishTestContext(t, b)
	done := startStatusChange(b, ctx, scardInfinite)
	awaitWaiters(t, b, 1)
	if err := b.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	select {
	case got := <-done:
		if got.rc != ScardECancelled {
			t.Errorf("GetStatusChange = 0x%08X, want SCARD_E_CANCELLED", got.rc)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("GetStatusChange still waiting 5 s after Close")
	}
}
