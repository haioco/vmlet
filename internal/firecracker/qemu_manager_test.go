package firecracker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/haioco/vmlet/internal/models"
)

func TestQEMUUnitAndStateNames(t *testing.T) {
	if got, want := qemuUnitName("vm-abc"), "vmlet-qemu@vm-abc.service"; got != want {
		t.Fatalf("qemuUnitName() = %q, want %q", got, want)
	}
	if got, want := qemuStateDir("/opt/vmlet/data", "vm-abc"), "/opt/vmlet/data/qemu/vm-abc"; got != want {
		t.Fatalf("qemuStateDir() = %q, want %q", got, want)
	}
}

func TestResolveQEMUDiskRequiresPreparedDisk(t *testing.T) {
	m := &Manager{workDir: t.TempDir()}
	vm := &models.MicroVMInstance{ID: "vm-qemu"}
	if _, err := m.resolveQEMUDisk(vm); err == nil || !strings.Contains(err.Error(), "no prepared disk") {
		t.Fatalf("resolveQEMUDisk(no disk) = %v, want no-prepared-disk error", err)
	}

	disk := filepath.Join(t.TempDir(), "windows.raw")
	if err := os.WriteFile(disk, []byte("not really a disk"), 0600); err != nil {
		t.Fatal(err)
	}
	vm.Metadata.Labels = map[string]string{models.LabelQEMUDiskPath: disk}
	got, err := m.resolveQEMUDisk(vm)
	if err != nil {
		t.Fatalf("resolveQEMUDisk(label) error: %v", err)
	}
	if got != disk {
		t.Fatalf("resolveQEMUDisk(label) = %q, want %q", got, disk)
	}
}

func TestResolveQEMUDiskPrefersExternalRootfs(t *testing.T) {
	m := &Manager{workDir: t.TempDir()}
	external := filepath.Join(t.TempDir(), "external.raw")
	other := filepath.Join(t.TempDir(), "other.raw")
	for _, path := range []string{external, other} {
		if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	vm := &models.MicroVMInstance{
		ID: "vm-qemu",
		Metadata: models.MicroVMMetadata{Labels: map[string]string{
			models.LabelExternalRootfs: external,
			models.LabelQEMUDiskPath:   other,
		}},
	}
	got, err := m.resolveQEMUDisk(vm)
	if err != nil {
		t.Fatalf("resolveQEMUDisk() error: %v", err)
	}
	if got != external {
		t.Fatalf("resolveQEMUDisk() = %q, want external rootfs %q", got, external)
	}
}

func TestQEMUISOPaths(t *testing.T) {
	vm := &models.MicroVMInstance{ID: "vm-qemu"}
	if got := qemuISOPaths(vm); got != nil {
		t.Fatalf("qemuISOPaths(empty) = %v, want nil", got)
	}
	vm.Metadata.Labels = map[string]string{
		models.LabelQEMUISOs: "/isos/windows.iso, /isos/virtio-win.iso,",
	}
	got := qemuISOPaths(vm)
	want := []string{"/isos/windows.iso", "/isos/virtio-win.iso"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("qemuISOPaths() = %v, want %v", got, want)
	}
}

func TestQEMUDiskDeletionGuard(t *testing.T) {
	// A prepared disk outside the storage backend must never be treated as
	// owned just because its path lives in a label.
	vm := &models.MicroVMInstance{ID: "vm-qemu"}
	vm.Metadata.Labels = map[string]string{models.LabelQEMUDiskPath: "/tmp/windows.raw"}
	if qemuDiskOwned(vm) {
		t.Fatal("qemuDiskOwned() = true for an external prepared disk")
	}
	vm.Metadata.Labels = map[string]string{models.LabelStorageOwner: models.StorageOwnerHaioflash}
	if qemuDiskOwned(vm) {
		t.Fatal("qemuDiskOwned() = true for haioflash-owned storage")
	}
	vm.Metadata.Labels = nil
	if !qemuDiskOwned(vm) {
		t.Fatal("qemuDiskOwned() = false for a vmlet-created disk")
	}
}
