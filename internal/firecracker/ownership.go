package firecracker

import (
	"errors"
	"fmt"

	"github.com/haioco/vmlet/internal/models"
)

// ErrForeignVolume is returned when a delete would destroy a disk that still
// belongs to another platform. Adopted VMs have an external_rootfs_path label:
// deleting the vmlet record must never reach the source platform's zvol.
var ErrForeignVolume = errors.New("refusing to delete a VM whose disk belongs to another platform")

// guardForeignVolume allows deletion only when vmlet owns the root disk.
//
// A VM with no external_rootfs_path is vmlet-created and safe to delete. An
// adopted/migrated VM is safe only after an operator explicitly sets
// storage_owner=vmlet (usually after the source platform has been retired and
// the disk ownership has been transferred). The default is to fail closed.
func guardForeignVolume(vm *models.MicroVMInstance) error {
	if vm == nil || vm.Metadata.Labels == nil {
		return nil
	}
	if vm.Metadata.Labels[models.LabelExternalRootfs] == "" {
		return nil
	}
	owner := vm.Metadata.Labels[models.LabelStorageOwner]
	if owner == models.StorageOwnerVMLET {
		return nil
	}
	return fmt.Errorf("%w: VM %s points at %s and storage_owner is %q; "+
		"set storage_owner=vmlet only after the other platform no longer owns that disk",
		ErrForeignVolume, vm.ID, vm.Metadata.Labels[models.LabelExternalRootfs], owner)
}
