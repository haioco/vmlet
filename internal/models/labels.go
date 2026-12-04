package models

// Labels used by vmlet to describe where a VM came from and who owns its
// storage. They are shared by the adopter (internal/adopt), the Firecracker
// manager and the HTTP layer, so they live here instead of in any one of them.
const (
	// LabelExternalRootfs points at a root disk vmlet did not create. For an
	// adopted VM it is the original platform's zvol or flat image.
	LabelExternalRootfs = "external_rootfs_path"
	// LabelAdoptedFrom records the platform a VM was imported from.
	LabelAdoptedFrom = "adopted_from"
	// LabelStorageOwner records who may create, resize or destroy the root
	// disk: "vmlet" or the source platform (for example "haioflash").
	LabelStorageOwner = "storage_owner"
	// LabelManagementMode records who controls the VM lifecycle: "inventory"
	// (read-only), "delegated" (the source platform's systemd unit) or
	// "native" (vmlet's own unit).
	LabelManagementMode = "management_mode"
	// LabelAdoptedUnit is the systemd unit that already runs an adopted VM
	// (for example firecracker-vm@<id>.service or a static unit).
	LabelAdoptedUnit = "haioflash_unit"
	// LabelConfigManaged is set to "true" once vmlet may generate or rewrite
	// the VM's config.json. Adopted VMs keep their original config verbatim
	// until an operator explicitly takes ownership.
	LabelConfigManaged = "config_managed"
	// LabelHypervisor persists the hypervisor choice on stores that predate
	// the hypervisor column. Values: "firecracker" or "qemu".
	LabelHypervisor = "vmlet_hypervisor"
	// LabelFirmware persists "bios" or "uefi".
	LabelFirmware = "vmlet_firmware"
	// LabelOSFamily persists "linux" or "windows".
	LabelOSFamily = "vmlet_os_family"
	// LabelDisplay persists the JSON-encoded DisplayConfig.
	LabelDisplay = "vmlet_display"
	// QEMU disk/image hints. The disk itself is a raw zvol or raw file.
	LabelQEMUDiskPath   = "qemu_disk_path"
	LabelQEMUDiskFormat = "qemu_disk_format"
	LabelQEMUAllowBlank = "qemu_allow_blank"
	// Optional install media, comma-separated absolute ISO paths, plus a
	// QEMU boot order such as "d" to boot the installer before the disk.
	LabelQEMUISOs      = "qemu_isos"
	LabelQEMUBootOrder = "qemu_boot_order"
)

// Values for LabelStorageOwner.
const (
	StorageOwnerVMLET     = "vmlet"
	StorageOwnerHaioflash = "haioflash"
)

// Values for LabelManagementMode.
const (
	ManagementModeInventory = "inventory"
	ManagementModeDelegated = "delegated"
	ManagementModeNative    = "native"
)

// Label returns the VM's label value, or "" when the VM has no labels. It keeps
// callers free of nil checks on Metadata.Labels.
func (m *MicroVMInstance) Label(key string) string {
	if m == nil || m.Metadata.Labels == nil {
		return ""
	}
	return m.Metadata.Labels[key]
}

// ManagementMode reports who currently controls the VM's lifecycle. A VM with
// no label is vmlet-created and therefore native.
func (m *MicroVMInstance) ManagementMode() string {
	if mode := m.Label(LabelManagementMode); mode != "" {
		return mode
	}
	return ManagementModeNative
}

// IsDelegated reports whether the source platform's systemd unit still owns the
// VM. Such a VM must never be started, stopped or deleted through vmlet's own
// unit template, and its config must not be regenerated.
func (m *MicroVMInstance) IsDelegated() bool {
	return m.ManagementMode() == ManagementModeDelegated
}

// IsInventoryOnly reports whether the record is read-only inventory: vmlet may
// display it but must not start, stop or delete it until an operator moves it
// to delegated or native.
func (m *MicroVMInstance) IsInventoryOnly() bool {
	return m.ManagementMode() == ManagementModeInventory
}
