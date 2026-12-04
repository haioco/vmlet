package firecracker

import (
	"errors"
	"testing"

	"github.com/haioco/vmlet/internal/models"
)

func TestGuardForeignVolume(t *testing.T) {
	tests := []struct {
		name    string
		vm      *models.MicroVMInstance
		wantErr bool
	}{
		{
			name: "vmlet-created disk is deletable",
			vm:   &models.MicroVMInstance{ID: "vm-new"},
		},
		{
			name: "adopted haioflash disk is protected",
			vm: &models.MicroVMInstance{
				ID: "vm-old",
				Metadata: models.MicroVMMetadata{Labels: map[string]string{
					models.LabelExternalRootfs: "/dev/zvol/default/haioflash-microvms/vm-old",
					models.LabelStorageOwner:   models.StorageOwnerHaioflash,
				}},
			},
			wantErr: true,
		},
		{
			name: "external disk with no owner is protected by default",
			vm: &models.MicroVMInstance{
				ID: "vm-unknown",
				Metadata: models.MicroVMMetadata{Labels: map[string]string{
					models.LabelExternalRootfs: "/dev/zvol/other/vm-unknown",
				}},
			},
			wantErr: true,
		},
		{
			name: "ownership explicitly transferred to vmlet is deletable",
			vm: &models.MicroVMInstance{
				ID: "vm-transferred",
				Metadata: models.MicroVMMetadata{Labels: map[string]string{
					models.LabelExternalRootfs: "/dev/zvol/default/haioflash-microvms/vm-transferred",
					models.LabelStorageOwner:   models.StorageOwnerVMLET,
				}},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := guardForeignVolume(tc.vm)
			if tc.wantErr {
				if !errors.Is(err, ErrForeignVolume) {
					t.Fatalf("guardForeignVolume() = %v, want ErrForeignVolume", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("guardForeignVolume() = %v, want nil", err)
			}
		})
	}
}
