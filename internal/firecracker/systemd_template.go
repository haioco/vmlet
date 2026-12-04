package firecracker

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// defaultServiceUnit is the shipped unit file every instance template is
// rendered from, and the installed name of a default-configured manager.
const defaultServiceUnit = "firecracker-vm@.service"

// defaultServiceTemplate is the unit template prefix a default-configured
// manager runs. Two vmlet processes on one host must use different prefixes
// (see Config.ServiceTemplate), or they overwrite each other's unit and fight
// over the same per-VM instances.
const defaultServiceTemplate = "firecracker-vm@"

// vmletManagedMarker is written into every unit vmlet generates. It is how a
// later run tells its own template apart from one installed by another
// microVM platform (notably haioflash, which also uses firecracker-vm@).
const vmletManagedMarker = "# Managed by vmlet"

// legacyVMLETMarker identifies units generated before vmletManagedMarker was
// introduced, so upgrading an existing vmlet host does not look like a
// foreign-template collision.
const legacyVMLETMarker = "Documentation=https://github.com/haioco/vmlet"

// systemdUnitDir is where vmlet installs its template unit. /etc takes
// precedence over /lib, so an install there overrides the distro packaging.
const systemdUnitDir = "/etc/systemd/system"

// ensureSystemdTemplate writes systemTemplateName with the work dir and
// Firecracker binary this manager was configured with, then reloads systemd.
//
// Without this a host inherits whatever template happens to be present, which
// on a machine that previously ran another microVM platform points at a
// directory that no longer exists. systemd then fails with "208/STDIN"
// (its StandardInput= file is missing), which says nothing about the real
// cause. Regenerating it from live configuration on every start makes the
// unit self-healing across renames of the work directory and binary.
func (m *Manager) ensureSystemdTemplate() error {
	// The installed unit is named after this manager's template prefix, so a
	// second vmlet on the same host (different work dir) gets its own unit
	// file instead of overwriting the first one's.
	unitPath := filepath.Join(systemdUnitDir, m.serviceTemplate+".service")

	rendered, err := renderSystemdTemplate(m.workDir, m.firecrackerBin)
	if err != nil {
		return err
	}

	// Never overwrite a unit that another platform installed under the same
	// template name. haioflash uses firecracker-vm@ too: replacing it would
	// change the unit under every live VM the next time systemd (re)loads it.
	existing, readErr := os.ReadFile(unitPath)
	if readErr == nil {
		if err := validateSystemdTemplateOwnership(existing, unitPath); err != nil {
			return err
		}
		// Skip the write (and the systemctl overhead) when nothing changed, so
		// a busy host does not reload systemd on every VM start.
		if string(existing) == rendered {
			return nil
		}
	} else if !os.IsNotExist(readErr) {
		// We cannot prove the template is ours; refuse rather than risk
		// overwriting a live platform's unit.
		return fmt.Errorf("cannot verify ownership of %s: %w", unitPath, readErr)
	} else if err := m.refuseActiveInstancesOfForeignTemplate(); err != nil {
		return err
	}

	info, err := os.Stat(systemdUnitDir)
	if err != nil || !info.IsDir() {
		if err == nil {
			return fmt.Errorf("%s is not a directory", systemdUnitDir)
		}
		// Non-systemd host (container, dev box): skip silently.
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat %s: %w", systemdUnitDir, err)
	}

	if err := os.WriteFile(unitPath, []byte(rendered), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", unitPath, err)
	}

	if _, err := exec.LookPath("systemctl"); err == nil {
		cmd := exec.Command("systemctl", "daemon-reload")
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl daemon-reload: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// renderSystemdTemplate substitutes the manager's paths into the shipped unit.
func renderSystemdTemplate(workDir, firecrackerBin string) (string, error) {
	templatePath := filepath.Join("systemd", defaultServiceUnit)
	raw, err := os.ReadFile(templatePath)
	if err != nil {
		// Fall back to a built-in copy so a binary run from another directory
		// still provisions a working unit.
		raw = []byte(builtinSystemdTemplate)
	}

	if workDir == "" {
		workDir = "/opt/vmlet/data"
	}
	if firecrackerBin == "" {
		firecrackerBin = "/usr/local/bin/firecracker"
	}

	rendered := strings.ReplaceAll(string(raw), "@WORK_DIR@", workDir)
	rendered = strings.ReplaceAll(rendered, "@FIRECRACKER_BIN@", firecrackerBin)
	if !strings.Contains(rendered, vmletManagedMarker) {
		rendered = vmletManagedMarker + " - do not edit; regenerated on every VM start\n" + rendered
	}
	return rendered, nil
}

// validateSystemdTemplateOwnership accepts only a template vmlet generated.
// An existing unit without the marker (or the marker vmlet wrote before the
// marker was introduced) is treated as another platform's unit: overwriting
// it would change the unit under its running VMs.
func validateSystemdTemplateOwnership(existing []byte, unitPath string) error {
	if strings.Contains(string(existing), vmletManagedMarker) ||
		strings.Contains(string(existing), legacyVMLETMarker) {
		return nil
	}
	return fmt.Errorf(
		"refusing to overwrite %s: it exists but was not generated by vmlet "+
			"(another microVM platform may be using the same template). "+
			"Set MICROVM_SERVICE_TEMPLATE to a vmlet-only prefix such as vmlet-vm@ and retry",
		unitPath,
	)
}

// refuseActiveInstancesOfForeignTemplate handles the narrow case where the
// template file is gone but instances of it are still running. This matters
// for the default firecracker-vm@ name, which haioflash also uses; a custom
// vmlet prefix is assumed to belong to vmlet.
func (m *Manager) refuseActiveInstancesOfForeignTemplate() error {
	if m.serviceTemplate != defaultServiceTemplate {
		return nil
	}

	out, err := exec.Command(
		"systemctl", "list-units", "--type=service", "--state=active",
		"--no-legend", "--plain", "--no-pager", m.serviceTemplate+"*.service",
	).CombinedOutput()
	if err != nil {
		// No systemd (container/dev host) or an unsupported query: the write
		// path below will create the template normally.
		return nil
	}

	var active []string
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		name := strings.TrimPrefix(fields[0], "●")
		if strings.HasPrefix(name, m.serviceTemplate) && name != m.serviceTemplate+".service" {
			active = append(active, name)
		}
	}
	if len(active) == 0 {
		return nil
	}
	return fmt.Errorf(
		"refusing to install %s: %d active unit(s) already use that template (%s). "+
			"Set MICROVM_SERVICE_TEMPLATE to a vmlet-only prefix such as vmlet-vm@ and retry",
		m.serviceTemplate+".service", len(active), strings.Join(active, ", "),
	)
}

// builtinSystemdTemplate is the fallback copy of systemd/firecracker-vm@.service
// used when the repo's unit file is not alongside the binary.
const builtinSystemdTemplate = "[Unit]\nDescription=Firecracker VM %i\nAfter=network.target\n\n[Service]\nType=simple\nExecStart=/bin/sh -c 'exec 3<>@WORK_DIR@/microvms/%i/console.in; exec @FIRECRACKER_BIN@ --api-sock /run/microvmsvc/%i.sock --config-file @WORK_DIR@/microvms/%i/config.json'\nStandardInput=file:@WORK_DIR@/microvms/%i/console.in\nStandardOutput=append:@WORK_DIR@/microvms/%i/console.log\nStandardError=append:@WORK_DIR@/microvms/%i/console.log\nKillMode=process\nTimeoutStopSec=30\nRestart=no\n"
