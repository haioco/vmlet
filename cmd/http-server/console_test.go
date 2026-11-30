package main

import (
	"os"
	"path/filepath"
	"testing"
)

func writeConsoleLog(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "console.log")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write log: %v", err)
	}
	return path
}

func TestReadConsoleWindowTail(t *testing.T) {
	path := writeConsoleLog(t, "0123456789")

	w, err := readConsoleWindow(path, -1, 4, 0)
	if err != nil {
		t.Fatalf("readConsoleWindow: %v", err)
	}
	if string(w.Data) != "6789" {
		t.Errorf("data = %q, want %q", string(w.Data), "6789")
	}
	if w.Start != 6 || w.Next != 10 || w.Size != 10 {
		t.Errorf("start=%d next=%d size=%d, want 6/10/10", w.Start, w.Next, w.Size)
	}
}

func TestReadConsoleWindowOffsetPolling(t *testing.T) {
	path := writeConsoleLog(t, "0123456789")

	w, err := readConsoleWindow(path, 4, 0, 0)
	if err != nil {
		t.Fatalf("readConsoleWindow: %v", err)
	}
	if string(w.Data) != "456789" || w.Next != 10 {
		t.Errorf("data=%q next=%d, want %q/10", string(w.Data), w.Next, "456789")
	}

	// A poll at the current end returns nothing but keeps the offset.
	w, err = readConsoleWindow(path, 10, 0, 0)
	if err != nil {
		t.Fatalf("readConsoleWindow: %v", err)
	}
	if len(w.Data) != 0 || w.Next != 10 {
		t.Errorf("data=%q next=%d, want empty/10", string(w.Data), w.Next)
	}
}

func TestReadConsoleWindowLimit(t *testing.T) {
	path := writeConsoleLog(t, "0123456789")

	w, err := readConsoleWindow(path, 0, 0, 3)
	if err != nil {
		t.Fatalf("readConsoleWindow: %v", err)
	}
	if string(w.Data) != "012" || w.Next != 3 {
		t.Errorf("data=%q next=%d, want %q/3", string(w.Data), w.Next, "012")
	}
}

// The log sweeper truncates in place, so a poller can hold an offset past the
// new end. Returning the start of the file is better than returning nothing
// forever.
func TestReadConsoleWindowTruncatedRestarts(t *testing.T) {
	path := writeConsoleLog(t, "abc")

	w, err := readConsoleWindow(path, 999, 0, 0)
	if err != nil {
		t.Fatalf("readConsoleWindow: %v", err)
	}
	if !w.Truncated {
		t.Error("truncated = false, want true")
	}
	if string(w.Data) != "abc" || w.Start != 0 || w.Next != 3 {
		t.Errorf("data=%q start=%d next=%d, want abc/0/3", string(w.Data), w.Start, w.Next)
	}
}

func TestReadConsoleWindowMissingFile(t *testing.T) {
	if _, err := readConsoleWindow(filepath.Join(t.TempDir(), "nope.log"), -1, 16, 0); err == nil {
		t.Fatal("expected an error for a missing console log")
	}
}
