package lifecycle

import (
	"context"

	"github.com/haioco/vmlet/internal/models"
)

// vmStatusAware is implemented by managers that can resolve liveness through
// the unit that actually owns a VM (for example an adopted, delegated VM whose
// source unit is not the manager's own template).
type vmStatusAware interface {
	GetMicroVMStatusFor(ctx context.Context, vm *models.MicroVMInstance) (models.MicroVMStatus, error)
}

// statusFor prefers the VM-aware status check and falls back to the
// ID-only API for managers that do not implement it.
func statusFor(ctx context.Context, manager interface {
	GetMicroVMStatus(context.Context, string) (models.MicroVMStatus, error)
}, vm *models.MicroVMInstance) (models.MicroVMStatus, error) {
	if aware, ok := manager.(vmStatusAware); ok {
		return aware.GetMicroVMStatusFor(ctx, vm)
	}
	return manager.GetMicroVMStatus(ctx, vm.ID)
}
