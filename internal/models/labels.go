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
	// LabelManagementMode records who controls the VM lifecycle: "delegated"
	// (the source platform's systemd unit) or "native" (vmlet's own unit).
	LabelManagementMode = "management_mode"
	// LabelConfigManaged is set to "true" once vmlet may generate or rewrite
	// the VM's config.json. Adopted VMs keep their original config verbatim
	// until an operator explicitly takes ownership.
	LabelConfigManaged = "config_managed"
)

// Values for LabelStorageOwner.
const (
	StorageOwnerVMLET     = "vmlet"
	StorageOwnerHaioflash = "haioflash"
)

// Values for LabelManagementMode.
const (
	ManagementModeDelegated = "delegated"
	ManagementModeNative    = "native"
)
