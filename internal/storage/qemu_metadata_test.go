package storage

import (
	"path/filepath"
	"testing"

	"github.com/haioco/vmlet/internal/models"
)

func TestQEMUMetadataRoundTrip(t *testing.T) {
	st, err := NewSQLiteStorage(filepath.Join(t.TempDir(), "vms-state.db"))
	if err != nil {
		t.Fatalf("NewSQLiteStorage: %v", err)
	}
	defer st.Close()

	want := &models.MicroVMInstance{
		ID:         "vm-qemu",
		Status:     models.MicroVMStatusStopped,
		Hypervisor: models.HypervisorQEMU,
		Firmware:   models.FirmwareUEFI,
		OSFamily:   models.OSFamilyWindows,
		Display: &models.DisplayConfig{
			Protocol: "spice",
			Password: "secret",
			Port:     5930,
		},
		Resources: models.ResourceSpecs{VCPUs: 4, MemoryMB: 8192, StorageMB: 51200},
		Metadata: models.MicroVMMetadata{Labels: map[string]string{
			"custom": "kept",
		}},
	}
	if err := st.SaveVM(want); err != nil {
		t.Fatalf("SaveVM: %v", err)
	}

	got, err := st.LoadVM("vm-qemu")
	if err != nil {
		t.Fatalf("LoadVM: %v", err)
	}
	if got.Hypervisor != models.HypervisorQEMU {
		t.Fatalf("Hypervisor = %q, want %q", got.Hypervisor, models.HypervisorQEMU)
	}
	if got.Firmware != models.FirmwareUEFI {
		t.Fatalf("Firmware = %q, want %q", got.Firmware, models.FirmwareUEFI)
	}
	if got.OSFamily != models.OSFamilyWindows {
		t.Fatalf("OSFamily = %q, want %q", got.OSFamily, models.OSFamilyWindows)
	}
	if got.Display == nil || got.Display.Protocol != "spice" || got.Display.Password != "secret" || got.Display.Port != 5930 {
		t.Fatalf("Display = %#v, want spice/secret/5930", got.Display)
	}
	if got.Metadata.Labels["custom"] != "kept" {
		t.Fatalf("custom label = %q, want kept", got.Metadata.Labels["custom"])
	}
	for _, key := range []string{
		models.LabelHypervisor,
		models.LabelFirmware,
		models.LabelOSFamily,
		models.LabelDisplay,
	} {
		if _, ok := got.Metadata.Labels[key]; ok {
			t.Fatalf("reserved label %q leaked into Metadata.Labels", key)
		}
	}
}
