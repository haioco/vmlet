package firecracker

import (
	"strings"
	"testing"
)

func TestValidateSystemdTemplateOwnership(t *testing.T) {
	tests := []struct {
		name    string
		unit    string
		wantErr bool
	}{
		{
			name: "vmlet marker is accepted",
			unit: vmletManagedMarker + "\n[Unit]\nDescription=Firecracker VM %i\n",
		},
		{
			name: "legacy vmlet unit without marker is accepted",
			unit: "[Unit]\nDocumentation=https://github.com/haioco/vmlet\nDescription=Firecracker VM %i\n",
		},
		{
			name:    "foreign template is rejected",
			unit:    "[Unit]\nDescription=haioflash microvm %i\nExecStart=/opt/haioflash/run %i\n",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateSystemdTemplateOwnership([]byte(tc.unit), "/etc/systemd/system/firecracker-vm@.service")
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected a foreign-template error, got nil")
				}
				if !strings.Contains(err.Error(), "MICROVM_SERVICE_TEMPLATE") {
					t.Fatalf("error = %v, want it to name the override variable", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateSystemdTemplateOwnership() = %v, want nil", err)
			}
		})
	}
}

func TestRenderSystemdTemplateCarriesMarker(t *testing.T) {
	rendered, err := renderSystemdTemplate("/opt/vmlet/data", "/usr/local/bin/firecracker")
	if err != nil {
		t.Fatalf("renderSystemdTemplate: %v", err)
	}
	if !strings.HasPrefix(rendered, vmletManagedMarker) {
		t.Errorf("rendered unit does not start with %q:\n%s", vmletManagedMarker, rendered)
	}
	if strings.Contains(rendered, "@WORK_DIR@") || strings.Contains(rendered, "@FIRECRACKER_BIN@") {
		t.Error("rendered unit still contains an unsubstituted placeholder")
	}
}
