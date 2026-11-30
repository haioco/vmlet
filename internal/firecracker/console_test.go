package firecracker

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestNormalizeConsoleInput(t *testing.T) {
	cases := []struct{ in, want string }{
		{"ls\n", "ls\r"},
		{"ls\r\n", "ls\r"},
		{"ls\r", "ls\r"},
		{"a\nb\r\nc\r", "a\rb\rc\r"},
		{"", ""},
	}
	for _, c := range cases {
		if got := normalizeConsoleInput(c.in); got != c.want {
			t.Errorf("normalizeConsoleInput(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// newConsoleTestManager builds a Manager with a work dir and a real FIFO at
// microvms/<id>/console.in.
func newConsoleTestManager(t *testing.T, vmID string) (*Manager, string) {
	t.Helper()
	dir := t.TempDir()
	vmDir := filepath.Join(dir, "microvms", vmID)
	if err := os.MkdirAll(vmDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	fifo := filepath.Join(vmDir, "console.in")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	return &Manager{workDir: dir}, fifo
}

// The keeper fd is the write side: one persistent fd means the pipe never loses
// its last writer, which is what used to make the guest stop reading input.
func TestWriteConsoleUsesKeeperFD(t *testing.T) {
	const vmID = "vm-console"
	m, fifo := newConsoleTestManager(t, vmID)

	if _, err := m.openConsoleWriter(vmID); err != nil {
		t.Fatalf("openConsoleWriter: %v", err)
	}

	// A reader stands in for Firecracker's stdin.
	r, err := os.OpenFile(fifo, os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("open reader: %v", err)
	}
	defer r.Close()

	n, err := m.WriteConsole(vmID, "hostname\n")
	if err != nil {
		t.Fatalf("WriteConsole: %v", err)
	}
	if n != len("hostname\r") {
		t.Errorf("wrote %d bytes, want %d", n, len("hostname\r"))
	}

	buf := make([]byte, 64)
	_ = r.SetReadDeadline(time.Now().Add(2 * time.Second))
	got, err := r.Read(buf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(buf[:got]) != "hostname\r" {
		t.Errorf("guest read %q, want %q", string(buf[:got]), "hostname\r")
	}
}

// A VM that is not running must not have input buffered into its pipe: it would
// sit there and execute on the next boot.
func TestWriteConsoleRefusesStoppedVM(t *testing.T) {
	const vmID = "vm-stopped-console"
	m, _ := newConsoleTestManager(t, vmID)

	if _, err := m.WriteConsole(vmID, "rm -rf /\n"); err == nil {
		t.Fatal("WriteConsole accepted input for a VM with no running unit")
	}
}

// After a vmlet restart the keeper fd is gone; the next write must re-open it.
func TestWriteConsoleReopensAfterRestart(t *testing.T) {
	const vmID = "vm-reopen"
	m, fifo := newConsoleTestManager(t, vmID)

	// Simulate a restart: a stale fd in the cache that is already closed.
	stale, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open stale: %v", err)
	}
	// Open the reader while a writer still exists, then drop both: a bare
	// O_RDONLY open would block once the FIFO has no writer.
	r, err := os.OpenFile(fifo, os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("open reader: %v", err)
	}
	defer r.Close()
	_ = stale.Close()
	m.consoleFIFOs.Store(vmID, stale)

	if _, err := m.WriteConsole(vmID, "echo ok\n"); err != nil {
		t.Fatalf("WriteConsole after stale fd: %v", err)
	}
	buf := make([]byte, 64)
	_ = r.SetReadDeadline(time.Now().Add(2 * time.Second))
	got, err := r.Read(buf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(buf[:got]) != "echo ok\r" {
		t.Errorf("guest read %q, want %q", string(buf[:got]), "echo ok\r")
	}
}
