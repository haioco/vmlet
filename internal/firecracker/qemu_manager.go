package firecracker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/haioco/vmlet/internal/models"
	"github.com/haioco/vmlet/internal/qemu"
)

const qemuUnitTemplate = "vmlet-qemu@"

// qemuUnitName is the systemd instance that owns one QEMU guest.
func qemuUnitName(vmID string) string {
	return qemuUnitTemplate + vmID + ".service"
}

func qemuStateDir(workDir, vmID string) string {
	return qemu.StateDir(workDir, vmID)
}

func qemuSpecPath(workDir, vmID string) string {
	return filepath.Join(qemuStateDir(workDir, vmID), "spec.json")
}

func qemuRunnerPath() string {
	if runner := strings.TrimSpace(os.Getenv("VMLET_QEMU_RUNNER")); runner != "" {
		return runner
	}
	return "/usr/local/bin/vmlet-qemu-run"
}

func qemuBinPath() string {
	if bin := strings.TrimSpace(os.Getenv("VMLET_QEMU_BIN")); bin != "" {
		return bin
	}
	return "qemu-system-x86_64"
}

// ensureQEMUTemplate installs the shared vmlet-qemu@.service. A foreign file is
// never overwritten: the marker check makes a second platform's unit visible
// instead of silently replacing it.
func (m *Manager) ensureQEMUTemplate() error {
	unitPath := filepath.Join(systemdUnitDir, qemuUnitTemplate+".service")
	if err := qemu.ValidateUnitPath(unitPath); err != nil {
		return err
	}
	rendered, err := qemu.RenderUnit(filepath.Join(m.workDir, "qemu"), qemuRunnerPath())
	if err != nil {
		return err
	}
	existing, readErr := os.ReadFile(unitPath)
	switch {
	case readErr == nil:
		if !qemu.ParseUnitOwner(existing) {
			return fmt.Errorf("refusing to overwrite foreign systemd unit %s; set VMLET_QEMU_UNIT or remove it", unitPath)
		}
		if string(existing) == rendered {
			return nil
		}
	case !os.IsNotExist(readErr):
		return fmt.Errorf("read %s: %w", unitPath, readErr)
	}
	if err := os.MkdirAll(filepath.Dir(unitPath), 0755); err != nil {
		return err
	}
	if err := os.WriteFile(unitPath, []byte(rendered), 0644); err != nil {
		return fmt.Errorf("write %s: %w", unitPath, err)
	}
	if out, err := exec.Command("systemctl", "daemon-reload").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl daemon-reload: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func qemuUnitIsActive(unit string) bool {
	switch serviceActiveState(unit) {
	case "active", "activating", "reloading":
		return true
	default:
		return false
	}
}

func (m *Manager) qemuStatus(ctx context.Context, vm *models.MicroVMInstance) (models.MicroVMStatus, error) {
	unit := qemuUnitName(vm.ID)
	switch serviceActiveState(unit) {
	case "active", "activating", "reloading":
		return models.MicroVMStatusRunning, nil
	case "failed":
		return models.MicroVMStatusError, nil
	default:
		return models.MicroVMStatusStopped, nil
	}
}

func (m *Manager) createQEMUMicroVM(ctx context.Context, vm *models.MicroVMInstance) error {
	vm.Status = models.MicroVMStatusCreating

	if vm.Firmware == "" {
		if vm.OSFamily == models.OSFamilyWindows {
			vm.Firmware = models.FirmwareUEFI
		} else {
			vm.Firmware = models.FirmwareBIOS
		}
	}
	if vm.OSFamily == "" {
		vm.OSFamily = models.OSFamilyLinux
	}

	diskPath, err := m.resolveQEMUDisk(vm)
	if err != nil {
		vm.Status = models.MicroVMStatusError
		return err
	}
	if err := m.ensureQEMUNetwork(ctx, vm); err != nil {
		vm.Status = models.MicroVMStatusError
		return err
	}
	if err := m.ensureQEMUTemplate(); err != nil {
		vm.Status = models.MicroVMStatusError
		return err
	}
	if err := m.writeQEMUSpec(vm, diskPath); err != nil {
		vm.Status = models.MicroVMStatusError
		return err
	}

	if err := m.startQEMUUnit(ctx, vm); err != nil {
		vm.Status = models.MicroVMStatusError
		return err
	}

	vm.Status = models.MicroVMStatusRunning
	vm.UpdateLastActivity()
	vm.SetAutoStart(true)
	if err := m.UpdateVMProcessInfo(vm); err != nil {
		fmt.Printf("Warning: failed to update QEMU process info for VM %s: %v\n", vm.ID, err)
	}
	return nil
}

// resolveQEMUDisk prefers an explicit prepared image (external_rootfs_path or
// qemu_disk_path). A blank zvol is allowed only with qemu_allow_blank=true so a
// Windows VM cannot silently boot an empty disk.
func (m *Manager) resolveQEMUDisk(vm *models.MicroVMInstance) (string, error) {
	for _, key := range []string{models.LabelExternalRootfs, models.LabelQEMUDiskPath} {
		if path := strings.TrimSpace(vm.Label(key)); path != "" {
			if _, err := os.Stat(path); err != nil {
				return "", fmt.Errorf("qemu disk %s: %w", path, err)
			}
			return path, nil
		}
	}
	if m.storageBackend != nil {
		path := m.storageBackend.GetDiskPath(vm.ID)
		if _, err := os.Stat(path); err == nil {
			return path, nil
		}
		if strings.EqualFold(vm.Label(models.LabelQEMUAllowBlank), "true") {
			sizeGB := int(vm.Resources.StorageMB / 1024)
			if sizeGB < 1 {
				sizeGB = 1
			}
			if _, err := m.storageBackend.CreateDisk(vm.ID, sizeGB); err != nil {
				return "", err
			}
			return m.storageBackend.GetDiskPath(vm.ID), nil
		}
	}
	return "", fmt.Errorf("qemu VM %s has no prepared disk: set %s or %s (or %s=true for a blank zvol)",
		vm.ID, models.LabelExternalRootfs, models.LabelQEMUDiskPath, models.LabelQEMUAllowBlank)
}

func (m *Manager) ensureQEMUNetwork(ctx context.Context, vm *models.MicroVMInstance) error {
	mode := vm.Network.AssignmentMethod
	if mode == "" && vm.Network.TAPDevice == "" {
		mode = models.NetworkModeDHCP
		vm.Network.AssignmentMethod = mode
	}
	if vm.Network.TAPDevice != "" {
		if mode == models.NetworkModeOVN {
			return nil
		}
		return m.networkManager.EnsureTAPReady(
			vm.Network.TAPDevice,
			vm.Network.BridgeName,
			vm.Network.BandwidthIngress,
			vm.Network.BandwidthEgress,
		)
	}
	switch mode {
	case models.NetworkModeNAT:
		info, err := m.networkManager.ConfigureNetwork(ctx, vm.ID, mode, vm.Network.MACAddress,
			vm.Network.BandwidthIngress, vm.Network.BandwidthEgress,
			vm.Network.IPv6Address, vm.Network.IPv6Gateway, vm.Network.IPv6PrefixLength, vm.Network.NetworkID)
		if err != nil {
			return fmt.Errorf("configure qemu NAT network: %w", err)
		}
		// configureNATNetwork creates the TAP on the NAT bridge but returns
		// only the guest address/MAC/SSH port. The data path needs the TAP.
		vm.Network.TAPDevice = ovnTAPName(vm.ID)
		vm.Network.BridgeName = m.networkManager.natBridge
		if vm.Network.MACAddress == "" {
			vm.Network.MACAddress = info.MACAddress
		}
		if vm.Network.IPAddress == "" {
			vm.Network.IPAddress = info.IPAddress
		}
		if vm.Network.SSHPort == 0 {
			vm.Network.SSHPort = info.SSHPort
		}
		return nil
	case models.NetworkModeDHCP, models.NetworkModeMACVLAN, models.NetworkModeIPv6Only, models.NetworkModeOVN:
		info, err := m.networkManager.ConfigureNetwork(ctx, vm.ID, mode, vm.Network.MACAddress,
			vm.Network.BandwidthIngress, vm.Network.BandwidthEgress,
			vm.Network.IPv6Address, vm.Network.IPv6Gateway, vm.Network.IPv6PrefixLength, vm.Network.NetworkID)
		if err != nil {
			return fmt.Errorf("configure qemu network: %w", err)
		}
		vm.Network.TAPDevice = info.TAPDevice
		vm.Network.BridgeName = info.BridgeName
		if vm.Network.MACAddress == "" {
			vm.Network.MACAddress = info.MACAddress
		}
		if vm.Network.IPAddress == "" {
			vm.Network.IPAddress = info.IPAddress
		}
		return nil
	default:
		return fmt.Errorf("qemu VM %s needs a TAP device for network mode %q", vm.ID, mode)
	}
}

func qemuOVMFPaths(vm *models.MicroVMInstance, stateDir string) (string, string, error) {
	if !strings.EqualFold(string(vm.Firmware), string(models.FirmwareUEFI)) {
		return "", "", nil
	}
	code := strings.TrimSpace(os.Getenv("VMLET_QEMU_OVMF_CODE"))
	if code == "" {
		code = "/usr/share/OVMF/OVMF_CODE_4M.fd"
	}
	if _, err := os.Stat(code); err != nil {
		return "", "", fmt.Errorf("qemu UEFI code %s: %w", code, err)
	}
	vars := filepath.Join(stateDir, "OVMF_VARS.fd")
	if _, err := os.Stat(vars); os.IsNotExist(err) {
		template := strings.TrimSpace(os.Getenv("VMLET_QEMU_OVMF_VARS_TEMPLATE"))
		if template == "" {
			template = "/usr/share/OVMF/OVMF_VARS_4M.fd"
		}
		data, err := os.ReadFile(template)
		if err != nil {
			return "", "", fmt.Errorf("qemu UEFI vars template %s: %w", template, err)
		}
		if err := os.WriteFile(vars, data, 0600); err != nil {
			return "", "", err
		}
	}
	return code, vars, nil
}

func (m *Manager) writeQEMUSpec(vm *models.MicroVMInstance, diskPath string) error {
	stateDir := qemuStateDir(m.workDir, vm.ID)
	if err := os.MkdirAll(stateDir, 0750); err != nil {
		return err
	}
	code, vars, err := qemuOVMFPaths(vm, stateDir)
	if err != nil {
		return err
	}
	display := (*qemu.Display)(nil)
	if vm.Display != nil {
		display = &qemu.Display{Protocol: vm.Display.Protocol, Password: vm.Display.Password, Port: vm.Display.Port}
	}
	spec := qemu.Spec{
		ID:         vm.ID,
		VCPUs:      vm.Resources.VCPUs,
		MemoryMB:   vm.Resources.MemoryMB,
		DiskPath:   diskPath,
		DiskFormat: strings.TrimSpace(vm.Label(models.LabelQEMUDiskFormat)),
		TAP:        vm.Network.TAPDevice,
		MAC:        vm.Network.MACAddress,
		QMPPath:    filepath.Join("/run/vmlet-qemu", vm.ID+".qmp"),
		PIDFile:    filepath.Join(stateDir, "qemu.pid"),
		SerialLog:  filepath.Join(stateDir, "serial.log"),
		Firmware:   strings.ToLower(string(vm.Firmware)),
		OVMFCode:   code,
		OVMFVars:   vars,
		Display:    display,
		HugePages:  strings.EqualFold(vm.Label("qemu_hugepages"), "true"),
		ISOs:       qemuISOPaths(vm),
		BootOrder:  strings.TrimSpace(vm.Label(models.LabelQEMUBootOrder)),
	}
	if spec.Firmware == "" {
		spec.Firmware = "bios"
	}
	for _, iso := range spec.ISOs {
		if _, err := os.Stat(iso); err != nil {
			return fmt.Errorf("qemu install media %s: %w", iso, err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(spec.QMPPath), 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(qemuSpecPath(m.workDir, vm.ID), data, 0600)
}

func qemuISOPaths(vm *models.MicroVMInstance) []string {
	raw := strings.TrimSpace(vm.Label(models.LabelQEMUISOs))
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if path := strings.TrimSpace(part); path != "" {
			out = append(out, path)
		}
	}
	return out
}

func (m *Manager) startQEMUUnit(ctx context.Context, vm *models.MicroVMInstance) error {
	unit := qemuUnitName(vm.ID)
	if qemuUnitIsActive(unit) {
		return nil
	}
	if err := m.ensureQEMUTemplate(); err != nil {
		return err
	}
	out, err := exec.Command("systemctl", "start", unit).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl start %s: %w (%s)", unit, err, strings.TrimSpace(string(out)))
	}
	if err := m.waitForQEMUReady(ctx, vm.ID, 60*time.Second); err != nil {
		return err
	}
	return nil
}

func (m *Manager) waitForQEMUReady(ctx context.Context, vmID string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	qmpPath := filepath.Join("/run/vmlet-qemu", vmID+".qmp")
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !qemuUnitIsActive(qemuUnitName(vmID)) {
			return fmt.Errorf("qemu unit %s is not active", qemuUnitName(vmID))
		}
		client, err := qemu.Dial(qmpPath, 2*time.Second)
		if err == nil {
			status, statusErr := client.QueryStatus()
			client.Close()
			if statusErr == nil && (status == "running" || status == "paused") {
				return nil
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("qemu VM %s did not become ready within %s", vmID, timeout)
}

func (m *Manager) startQEMUMicroVM(ctx context.Context, vm *models.MicroVMInstance) error {
	if _, err := os.Stat(qemuSpecPath(m.workDir, vm.ID)); err != nil {
		return fmt.Errorf("cannot start qemu VM %s: missing spec at %s", vm.ID, qemuSpecPath(m.workDir, vm.ID))
	}
	// Resource or display changes made while the guest was stopped only live
	// in SQLite; rewrite the spec so the next boot uses them.
	if err := m.refreshQEMUSpec(vm); err != nil {
		return err
	}
	if vm.Network.TAPDevice != "" && vm.Network.AssignmentMethod != models.NetworkModeOVN {
		if err := m.networkManager.EnsureTAPReady(vm.Network.TAPDevice, vm.Network.BridgeName,
			vm.Network.BandwidthIngress, vm.Network.BandwidthEgress); err != nil {
			return fmt.Errorf("ensure qemu TAP: %w", err)
		}
	}
	if err := m.startQEMUUnit(ctx, vm); err != nil {
		return err
	}
	vm.Status = models.MicroVMStatusRunning
	vm.UpdateLastActivity()
	vm.SetAutoStart(true)
	if err := m.UpdateVMProcessInfo(vm); err != nil {
		fmt.Printf("Warning: failed to update QEMU process info for VM %s: %v\n", vm.ID, err)
	}
	return nil
}

// refreshQEMUSpec rewrites spec.json from the current model while keeping the
// disk that was resolved at create time. A changed disk label wins.
func (m *Manager) refreshQEMUSpec(vm *models.MicroVMInstance) error {
	data, err := os.ReadFile(qemuSpecPath(m.workDir, vm.ID))
	if err != nil {
		return err
	}
	var existing qemu.Spec
	if err := json.Unmarshal(data, &existing); err != nil {
		return fmt.Errorf("parse existing qemu spec: %w", err)
	}
	disk := existing.DiskPath
	if resolved, err := m.resolveQEMUDisk(vm); err == nil {
		disk = resolved
	}
	if disk == "" {
		return fmt.Errorf("qemu VM %s has no disk in spec or labels", vm.ID)
	}
	return m.writeQEMUSpec(vm, disk)
}

func (m *Manager) stopQEMUMicroVM(ctx context.Context, vm *models.MicroVMInstance, force bool) error {
	unit := qemuUnitName(vm.ID)
	vm.Status = models.MicroVMStatusStopping
	if !force && qemuUnitIsActive(unit) {
		if client, err := qemu.Dial(filepath.Join("/run/vmlet-qemu", vm.ID+".qmp"), 2*time.Second); err == nil {
			_ = client.SystemPowerdown()
			client.Close()
			deadline := time.Now().Add(120 * time.Second)
			for time.Now().Before(deadline) && qemuUnitIsActive(unit) {
				time.Sleep(1 * time.Second)
			}
		}
	}
	if qemuUnitIsActive(unit) {
		if err := m.stopUnit(ctx, vm.ID, unit, force); err != nil {
			vm.Status = models.MicroVMStatusError
			return err
		}
	}
	vm.Status = models.MicroVMStatusStopped
	vm.UpdateLastActivity()
	vm.ClearProcessInfo()
	os.Remove(filepath.Join(qemuStateDir(m.workDir, vm.ID), "qemu.pid"))
	return nil
}

func (m *Manager) deleteQEMUMicroVM(ctx context.Context, vm *models.MicroVMInstance) error {
	if err := m.stopQEMUMicroVM(ctx, vm, true); err != nil {
		return err
	}
	if mode := vm.Network.AssignmentMethod; mode == models.NetworkModeDHCP || mode == models.NetworkModeNAT ||
		mode == models.NetworkModeMACVLAN || mode == models.NetworkModeIPv6Only || mode == models.NetworkModeOVN {
		if err := m.networkManager.CleanupNetwork(ctx, vm.ID, mode); err != nil {
			fmt.Printf("Warning: qemu network cleanup for %s: %v\n", vm.ID, err)
		}
	}
	diskOwned := qemuDiskOwned(vm)
	if diskOwned && m.storageBackend != nil {
		if err := m.storageBackend.DeleteDisk(vm.ID); err != nil {
			return fmt.Errorf("delete qemu disk: %w", err)
		}
	}
	if err := os.RemoveAll(qemuStateDir(m.workDir, vm.ID)); err != nil {
		return err
	}
	return nil
}

// qemuDiskOwned reports whether the storage backend's disk for this VM may be
// destroyed. Any external path (adopted or prepared) is not vmlet's to delete.
func qemuDiskOwned(vm *models.MicroVMInstance) bool {
	if strings.TrimSpace(vm.Label(models.LabelExternalRootfs)) != "" {
		return false
	}
	if strings.TrimSpace(vm.Label(models.LabelQEMUDiskPath)) != "" {
		return false
	}
	return !strings.EqualFold(vm.Label(models.LabelStorageOwner), models.StorageOwnerHaioflash)
}

func (m *Manager) qemuProcessInfo(vm *models.MicroVMInstance) (*models.ProcessInfo, error) {
	unit := qemuUnitName(vm.ID)
	out, err := exec.Command("systemctl", "show", "--property=MainPID", "--value", unit).CombinedOutput()
	if err != nil {
		return nil, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 0 {
		return nil, fmt.Errorf("qemu unit %s has no MainPID", unit)
	}
	return &models.ProcessInfo{
		PID:        pid,
		StartTime:  time.Now(),
		ConfigPath: qemuSpecPath(m.workDir, vm.ID),
		SocketPath: filepath.Join("/run/vmlet-qemu", vm.ID+".qmp"),
	}, nil
}

// QEMUCapabilities reports the QEMU host prerequisites to the API. QEMU is
// optional; a Firecracker-only host simply reports qemu=false.
func (m *Manager) QEMUCapabilities() map[string]interface{} {
	return m.qemuCapabilities()
}

// qemuCapabilities reports the host prerequisites an operator cares about
// before creating a Windows VM.
func (m *Manager) qemuCapabilities() map[string]interface{} {
	bin := qemuBinPath()
	path, err := exec.LookPath(bin)
	qemuOK := err == nil
	kvm, kvmErr := os.Stat("/dev/kvm")
	code := strings.TrimSpace(os.Getenv("VMLET_QEMU_OVMF_CODE"))
	if code == "" {
		code = "/usr/share/OVMF/OVMF_CODE_4M.fd"
	}
	_, codeErr := os.Stat(code)
	return map[string]interface{}{
		"qemu_binary": bin,
		"qemu_path":   path,
		"qemu":        qemuOK,
		"kvm":         kvmErr == nil && kvm.Mode()&os.ModeDevice != 0,
		"ovmf_code":   code,
		"ovmf":        codeErr == nil,
	}
}
