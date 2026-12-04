package main

import (
	"strings"
	"testing"

	"github.com/haioco/vmlet/internal/models"
)

func TestRegenerateVMConfigJSONRefusesAdoptedVM(t *testing.T) {
	vm := &models.MicroVMInstance{
		ID: "vm-adopted",
		Metadata: models.MicroVMMetadata{Labels: map[string]string{
			models.LabelAdoptedFrom:   "haioflash",
			models.LabelConfigManaged: "",
		}},
	}

	err := regenerateVMConfigJSON(vm)
	if err == nil {
		t.Fatal("expected adopted VM config regeneration to be refused")
	}
	if !strings.Contains(err.Error(), "config_managed") {
		t.Fatalf("error = %v, want it to explain the config_managed opt-in", err)
	}
}
