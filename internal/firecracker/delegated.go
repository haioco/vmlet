package firecracker

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/haioco/vmlet/internal/models"
)

var (
	// ErrDelegatedUnitMissing means an adopted VM is marked delegated but has
	// no source-systemd unit recorded. Without a unit there is no safe way to
	// control it, so every lifecycle call fails closed.
	ErrDelegatedUnitMissing = errors.New("delegated VM has no source systemd unit")
	// ErrReadOnlyInventory means the record was adopted for visibility only.
	// Operators must move it to delegated or native before controlling it.
	ErrReadOnlyInventory = errors.New("VM is read-only inventory")
	// ErrSplitBrain means another unit (the source platform's or vmlet's) is
	// already active for the same VM. Starting a second writer on one zvol can
	// corrupt the disk, so the start is refused.
	ErrSplitBrain = errors.New("another systemd unit is already running this VM")
)

// ServiceNameFor resolves the systemd unit that currently owns a VM.
//
//   - delegated: the recorded source unit (haioflash_unit), never the manager
//     template;
//   - everything else: the manager's own template instance.
//
// The per-VM override is what lets vmlet stop/start an adopted haioflash VM
// without installing or touching firecracker-vm@.service.
func (m *Manager) ServiceNameFor(vm *models.MicroVMInstance) string {
	if vm == nil {
		return ""
	}
	if vm.IsDelegated() {
		if unit := strings.TrimSpace(vm.Label(models.LabelAdoptedUnit)); unit != "" {
			return unit
		}
	}
	return m.ServiceName(vm.ID)
}

// delegatedUnit returns the recorded source unit or a fail-closed error.
func (m *Manager) delegatedUnit(vm *models.MicroVMInstance) (string, error) {
	if vm == nil {
		return "", fmt.Errorf("microvm cannot be nil")
	}
	if vm.IsInventoryOnly() {
		return "", fmt.Errorf("%w: VM %s", ErrReadOnlyInventory, vm.ID)
	}
	if !vm.IsDelegated() {
		return "", fmt.Errorf("VM %s is not delegated", vm.ID)
	}
	unit := strings.TrimSpace(vm.Label(models.LabelAdoptedUnit))
	if unit == "" {
		return "", fmt.Errorf("%w: VM %s", ErrDelegatedUnitMissing, vm.ID)
	}
	return unit, nil
}

// unitLoadState returns systemd's LoadState for a unit (loaded/not-found/...).
func unitLoadState(serviceName string) string {
	out, _ := exec.Command("systemctl", "show", "--property=LoadState", "--value", serviceName).CombinedOutput()
	return strings.TrimSpace(string(out))
}

// unitIsActive reports whether systemd considers the unit live, including the
// transient activating/reloading states.
func unitIsActive(serviceName string) bool {
	switch serviceActiveState(serviceName) {
	case "active", "activating", "reloading":
		return true
	}
	return false
}

// StartDelegatedMicroVM starts an adopted VM through its original systemd unit.
// It never installs vmlet's template, never writes config.json and never
// touches the zvol: the source platform remains the owner of those.
func (m *Manager) StartDelegatedMicroVM(ctx context.Context, vm *models.MicroVMInstance) error {
	unit, err := m.delegatedUnit(vm)
	if err != nil {
		return err
	}
	if state := unitLoadState(unit); state == "not-found" || state == "" {
		return fmt.Errorf("%w: unit %s is %q", ErrDelegatedUnitMissing, unit, state)
	}

	// Idempotent: an already-active unit is the desired state.
	if unitIsActive(unit) {
		vm.Status = models.MicroVMStatusRunning
		vm.UpdateLastActivity()
		if info, infoErr := m.getUnitProcessInfo(unit, vm.ID); infoErr == nil {
			vm.ProcessInfo = info
		}
		return nil
	}

	// Refuse split-brain: if vmlet's own template instance is active for the
	// same VM, starting the source unit would put two writers on one disk.
	if m.IsVMProcessRunning(vm.ID) {
		return fmt.Errorf("%w: vmlet unit %s is active while delegated unit %s is not",
			ErrSplitBrain, m.ServiceName(vm.ID), unit)
	}

	// The source unit normally owns the pre-wired fc-* TAP. If the host
	// rebooted, the TAP may be gone; recreate the same name on the same bridge
	// so the public address is preserved. This is a no-op for an existing TAP.
	if tap := vm.Network.TAPDevice; tap != "" && vm.Network.AssignmentMethod != models.NetworkModeOVN {
		if err := m.networkManager.EnsureTAPReady(
			tap,
			vm.Network.BridgeName,
			vm.Network.BandwidthIngress,
			vm.Network.BandwidthEgress,
		); err != nil {
			return fmt.Errorf("failed to ensure TAP device %s ready: %w", tap, err)
		}
	}

	vm.Status = models.MicroVMStatusCreating
	out, err := exec.Command("systemctl", "start", unit).CombinedOutput()
	if err != nil {
		vm.Status = models.MicroVMStatusError
		return fmt.Errorf("systemctl start %s: %w (%s)", unit, err, strings.TrimSpace(string(out)))
	}

	if err := waitForUnitActive(unit, 30*time.Second); err != nil {
		vm.Status = models.MicroVMStatusError
		return fmt.Errorf("delegated unit %s did not become active: %w", unit, err)
	}

	vm.Status = models.MicroVMStatusRunning
	vm.UpdateLastActivity()
	// Deliberately do not SetAutoStart(true): an adopted VM's boot policy
	// belongs to the source platform until an operator takes it over natively.
	if info, infoErr := m.getUnitProcessInfo(unit, vm.ID); infoErr == nil {
		vm.ProcessInfo = info
	} else {
		fmt.Printf("Warning: failed to read process info for delegated VM %s: %v\n", vm.ID, infoErr)
	}
	return nil
}

// StopDelegatedMicroVM stops an adopted VM through its source unit. The TAP,
// config and zvol are left in place so the source platform can be restarted.
func (m *Manager) StopDelegatedMicroVM(ctx context.Context, vm *models.MicroVMInstance, force bool) error {
	unit, err := m.delegatedUnit(vm)
	if err != nil {
		return err
	}
	if !vm.CanBeStopped() && !force {
		return fmt.Errorf("microvm %s cannot be stopped, current status: %s", vm.ID, vm.Status)
	}

	vm.Status = models.MicroVMStatusStopping
	if err := m.stopUnit(ctx, vm.ID, unit, force); err != nil {
		vm.Status = models.MicroVMStatusError
		return err
	}
	vm.Status = models.MicroVMStatusStopped
	vm.UpdateLastActivity()
	vm.ClearProcessInfo()
	return nil
}

// GetMicroVMStatusFor is the VM-aware status check. Delegated and inventory
// records are resolved through their recorded unit instead of the manager's
// template, so an adopted haioflash VM does not look stopped.
func (m *Manager) GetMicroVMStatusFor(ctx context.Context, vm *models.MicroVMInstance) (models.MicroVMStatus, error) {
	if vm == nil {
		return models.MicroVMStatusError, fmt.Errorf("microvm cannot be nil")
	}
	if vm.IsInventoryOnly() || vm.IsDelegated() {
		unit := strings.TrimSpace(vm.Label(models.LabelAdoptedUnit))
		if unit == "" {
			return models.MicroVMStatusStopped, nil
		}
		switch serviceActiveState(unit) {
		case "active", "activating", "reloading":
			return models.MicroVMStatusRunning, nil
		case "failed":
			return models.MicroVMStatusError, nil
		default:
			return models.MicroVMStatusStopped, nil
		}
	}
	if vm.IsQEMU() {
		return m.qemuStatus(ctx, vm)
	}
	return m.GetMicroVMStatus(ctx, vm.ID)
}

// IsVMProcessRunningFor is the VM-aware liveness check. It resolves an adopted
// VM's source unit and otherwise falls back to the manager template.
func (m *Manager) IsVMProcessRunningFor(vm *models.MicroVMInstance) bool {
	if vm == nil {
		return false
	}
	if vm.IsInventoryOnly() || vm.IsDelegated() {
		unit := strings.TrimSpace(vm.Label(models.LabelAdoptedUnit))
		if unit == "" {
			return false
		}
		return unitIsActive(unit)
	}
	if vm.IsQEMU() {
		return qemuUnitIsActive(qemuUnitName(vm.ID))
	}
	return m.IsVMProcessRunning(vm.ID)
}

// GetVMProcessInfoFor returns process information from the unit that actually
// owns the VM. Delegated records use the source unit's MainPID; native records
// keep the existing PID-file path.
func (m *Manager) GetVMProcessInfoFor(vm *models.MicroVMInstance) (*models.ProcessInfo, error) {
	if vm == nil {
		return nil, fmt.Errorf("microvm cannot be nil")
	}
	if vm.IsInventoryOnly() || vm.IsDelegated() {
		unit := strings.TrimSpace(vm.Label(models.LabelAdoptedUnit))
		if unit == "" {
			return nil, fmt.Errorf("%w: VM %s", ErrDelegatedUnitMissing, vm.ID)
		}
		return m.getUnitProcessInfo(unit, vm.ID)
	}
	if vm.IsQEMU() {
		return m.qemuProcessInfo(vm)
	}
	return m.GetVMProcessInfo(vm.ID)
}

// getUnitProcessInfo reads the MainPID from systemd. The config/socket paths
// are best-effort display data; lifecycle decisions never use them.
func (m *Manager) getUnitProcessInfo(unit, vmID string) (*models.ProcessInfo, error) {
	out, err := exec.Command("systemctl", "show", "--property=MainPID", "--value", unit).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("systemctl show %s: %w", unit, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 0 {
		return nil, fmt.Errorf("unit %s has no MainPID", unit)
	}
	return &models.ProcessInfo{
		PID:        pid,
		StartTime:  time.Now(),
		ConfigPath: "",
		SocketPath: m.socketPathFor(vmID),
	}, nil
}

// waitForUnitActive polls systemd until the unit is active or the timeout
// expires. A failed unit returns immediately instead of waiting out the full
// timeout.
func waitForUnitActive(unit string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		switch serviceActiveState(unit) {
		case "active":
			return nil
		case "failed":
			return fmt.Errorf("unit %s is failed", unit)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout after %s (state=%s)", timeout, serviceActiveState(unit))
		}
		time.Sleep(500 * time.Millisecond)
	}
}
