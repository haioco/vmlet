package firecracker

import (
	"errors"
	"testing"

	"github.com/haioco/vmlet/internal/models"
)

func TestServiceNameFor(t *testing.T) {
	m := &Manager{serviceTemplate: "vmlet-vm@"}

	native := &models.MicroVMInstance{ID: "vm-native"}
	if got, want := m.ServiceNameFor(native), "vmlet-vm@vm-native.service"; got != want {
		t.Fatalf("native ServiceNameFor() = %q, want %q", got, want)
	}

	delegated := &models.MicroVMInstance{
		ID: "vm-old",
		Metadata: models.MicroVMMetadata{Labels: map[string]string{
			models.LabelManagementMode: models.ManagementModeDelegated,
			models.LabelAdoptedUnit:    "firecracker-vm@vm-old.service",
		}},
	}
	if got, want := m.ServiceNameFor(delegated), "firecracker-vm@vm-old.service"; got != want {
		t.Fatalf("delegated ServiceNameFor() = %q, want %q", got, want)
	}

	inventory := &models.MicroVMInstance{
		ID: "vm-inventory",
		Metadata: models.MicroVMMetadata{Labels: map[string]string{
			models.LabelManagementMode: models.ManagementModeInventory,
			models.LabelAdoptedUnit:    "firecracker-vm-vm-inventory.service",
		}},
	}
	if got, want := m.ServiceNameFor(inventory), "vmlet-vm@vm-inventory.service"; got != want {
		t.Fatalf("inventory ServiceNameFor() = %q, want %q", got, want)
	}
}

func TestDelegatedUnitFailsClosed(t *testing.T) {
	m := &Manager{serviceTemplate: "vmlet-vm@"}

	if _, err := m.delegatedUnit(&models.MicroVMInstance{ID: "vm-native"}); err == nil {
		t.Fatal("delegatedUnit(native) = nil, want error")
	}

	inventory := &models.MicroVMInstance{
		ID: "vm-inventory",
		Metadata: models.MicroVMMetadata{Labels: map[string]string{
			models.LabelManagementMode: models.ManagementModeInventory,
			models.LabelAdoptedUnit:    "firecracker-vm@vm-inventory.service",
		}},
	}
	if _, err := m.delegatedUnit(inventory); !errors.Is(err, ErrReadOnlyInventory) {
		t.Fatalf("delegatedUnit(inventory) = %v, want ErrReadOnlyInventory", err)
	}

	missingUnit := &models.MicroVMInstance{
		ID: "vm-missing",
		Metadata: models.MicroVMMetadata{Labels: map[string]string{
			models.LabelManagementMode: models.ManagementModeDelegated,
		}},
	}
	if _, err := m.delegatedUnit(missingUnit); !errors.Is(err, ErrDelegatedUnitMissing) {
		t.Fatalf("delegatedUnit(missing) = %v, want ErrDelegatedUnitMissing", err)
	}
}
