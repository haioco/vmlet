package qemu

import (
	"fmt"
	"path/filepath"
	"strings"
)

// Spec is everything vmlet needs to describe one QEMU/KVM guest. It is written
// to <state>/spec.json and read by the vmlet-qemu-run helper, so the argv can be
// rebuilt without the API process being involved.
type Spec struct {
	ID         string `json:"id"`
	VCPUs      uint32 `json:"vcpus"`
	MemoryMB   uint32 `json:"memory_mb"`
	DiskPath   string `json:"disk_path"`
	DiskFormat string `json:"disk_format,omitempty"`

	TAP       string `json:"tap,omitempty"`
	MAC       string `json:"mac,omitempty"`
	QMPPath   string `json:"qmp_path"`
	PIDFile   string `json:"pid_file"`
	SerialLog string `json:"serial_log"`

	Firmware string `json:"firmware,omitempty"` // "" or "bios" | "uefi"
	OVMFCode string `json:"ovmf_code,omitempty"`
	OVMFVars string `json:"ovmf_vars,omitempty"`

	Display   *Display `json:"display,omitempty"`
	HugePages bool     `json:"hugepages,omitempty"`
	// ISOs are optional install/driver media. They are attached as read-only
	// CD-ROMs; BootOrder="d" makes the first one boot before the disk so an
	// operator can install Windows through SPICE, then clear the label.
	ISOs      []string `json:"isos,omitempty"`
	BootOrder string   `json:"boot_order,omitempty"`
	Extra     []string `json:"extra,omitempty"`
}

// Display describes the optional SPICE endpoint. QEMU binds it to loopback;
// spice-gateway is the only process that should expose it to clients.
type Display struct {
	Protocol string `json:"protocol,omitempty"` // "spice" or "vnc"
	Password string `json:"password,omitempty"`
	Port     int    `json:"port,omitempty"`
}

// BuildArgv renders a deterministic QEMU command line for a Windows or Linux
// guest. Every option is explicit: QEMU's default devices, default config files
// and default display are all disabled so the result does not depend on the
// host's /etc/qemu or on which distro built QEMU.
func BuildArgv(spec Spec) ([]string, error) {
	if strings.TrimSpace(spec.ID) == "" {
		return nil, fmt.Errorf("qemu: spec id is required")
	}
	if spec.VCPUs == 0 {
		return nil, fmt.Errorf("qemu: vcpus must be at least 1")
	}
	if spec.VCPUs > 128 {
		return nil, fmt.Errorf("qemu: vcpus %d exceeds 128", spec.VCPUs)
	}
	if spec.MemoryMB < 128 {
		return nil, fmt.Errorf("qemu: memory_mb must be at least 128")
	}
	if strings.TrimSpace(spec.DiskPath) == "" {
		return nil, fmt.Errorf("qemu: disk_path is required")
	}
	if strings.TrimSpace(spec.QMPPath) == "" {
		return nil, fmt.Errorf("qemu: qmp_path is required")
	}

	format := strings.TrimSpace(spec.DiskFormat)
	if format == "" {
		format = "raw"
	}
	if format != "raw" {
		// qcow2 on a ZFS zvol defeats thin provisioning, discard and ZFS
		// snapshots. Windows images are converted to raw before import.
		return nil, fmt.Errorf("qemu: disk_format %q is not supported; use raw", format)
	}

	machine := "q35,accel=kvm,kernel-irqchip=split"
	if spec.HugePages {
		machine += ",memory-backend=mem"
	}

	argv := []string{
		"qemu-system-x86_64",
		"-name", "vmlet-" + spec.ID,
		"-no-user-config",
		"-nodefaults",
		"-rtc", "base=utc,driftfix=slew",
		"-global", "kvm-pit.lost_tick_policy=discard",
		"-sandbox", "on,obsolete=deny,elevateprivileges=deny,spawn=deny,resourcecontrol=deny",
	}

	if spec.HugePages {
		argv = append(argv,
			"-object", fmt.Sprintf("memory-backend-memfd,id=mem,size=%dM,share=on,hugetlb=on,hugetlbsize=2M", spec.MemoryMB),
		)
	} else {
		argv = append(argv,
			"-object", fmt.Sprintf("memory-backend-memfd,id=mem,size=%dM,share=on", spec.MemoryMB),
		)
		machine += ",memory-backend=mem"
	}

	argv = append(argv,
		"-machine", machine,
		"-cpu", "host,migratable=off,hv_relaxed=on,hv_vapic=on,hv_spinlocks=0x1fff,hv_time=on,hv_synic=on,hv_stimer=on,hv_tlbflush=on,hv_ipi=on,hv_reset=on",
		"-smp", fmt.Sprintf("sockets=1,cores=%d,threads=1", spec.VCPUs),
	)

	// UEFI: code pflash is read-only and shared; vars must be a writable
	// per-VM copy or every guest would share one boot entry store.
	switch strings.ToLower(strings.TrimSpace(spec.Firmware)) {
	case "", "bios":
	case "uefi":
		if spec.OVMFCode == "" || spec.OVMFVars == "" {
			return nil, fmt.Errorf("qemu: uefi requires ovmf_code and ovmf_vars")
		}
		argv = append(argv,
			"-drive", "if=pflash,format=raw,readonly=on,file="+spec.OVMFCode,
			"-drive", "if=pflash,format=raw,file="+spec.OVMFVars,
		)
	default:
		return nil, fmt.Errorf("qemu: unsupported firmware %q", spec.Firmware)
	}

	// Raw zvol on the virtio-scsi bus. cache=none keeps the host page cache
	// out of the guest's write path; io_uring matches the ZFS backend.
	argv = append(argv,
		"-device", "virtio-scsi-pci,id=scsi0",
		"-drive", fmt.Sprintf("file=%s,if=none,id=disk0,format=raw,cache=none,aio=io_uring,discard=unmap", spec.DiskPath),
		"-device", "scsi-hd,drive=disk0,bus=scsi0.0,bootindex=1",
	)

	for _, iso := range spec.ISOs {
		iso = strings.TrimSpace(iso)
		if iso == "" {
			continue
		}
		if strings.ContainsAny(iso, ",\r\n") {
			return nil, fmt.Errorf("qemu: iso path %q contains an unsupported character", iso)
		}
		argv = append(argv, "-drive", "file="+iso+",media=cdrom,readonly=on")
	}
	if spec.BootOrder != "" {
		order := strings.ToLower(strings.TrimSpace(spec.BootOrder))
		for _, c := range order {
			if !strings.ContainsRune("abcdn", c) {
				return nil, fmt.Errorf("qemu: invalid boot order %q", spec.BootOrder)
			}
		}
		argv = append(argv, "-boot", "order="+order)
	}

	if spec.TAP != "" {
		queues := int(spec.VCPUs)
		if queues > 8 {
			queues = 8
		}
		if queues < 1 {
			queues = 1
		}
		netdev := fmt.Sprintf("tap,id=net0,ifname=%s,script=no,downscript=no,vhost=on,queues=%d", spec.TAP, queues)
		device := "virtio-net-pci,netdev=net0"
		if spec.MAC != "" {
			device += ",mac=" + spec.MAC
		}
		device += fmt.Sprintf(",mq=on,vectors=%d", 2*queues+2)
		argv = append(argv, "-netdev", netdev, "-device", device)
	}

	argv = append(argv,
		"-device", "virtio-balloon-pci,free-page-reporting=on",
		"-device", "virtio-rng-pci",
		"-device", "qemu-xhci,id=xhci",
		"-device", "usb-kbd,bus=xhci.0",
		"-device", "usb-tablet,bus=xhci.0",
		"-device", "virtio-vga",
	)

	if spec.SerialLog != "" {
		argv = append(argv, "-serial", "file:"+spec.SerialLog)
	}

	if spec.Display != nil {
		protocol := strings.ToLower(strings.TrimSpace(spec.Display.Protocol))
		switch protocol {
		case "", "none":
			argv = append(argv, "-display", "none")
		case "spice":
			port := spec.Display.Port
			if port == 0 {
				port = 5901
			}
			if port < 1024 || port > 65535 {
				return nil, fmt.Errorf("qemu: spice port %d is out of range", port)
			}
			if strings.ContainsAny(spec.Display.Password, ",\r\n") {
				return nil, fmt.Errorf("qemu: spice password must not contain commas or newlines")
			}
			spice := fmt.Sprintf("port=%d,addr=127.0.0.1,disable-ticketing=on", port)
			if spec.Display.Password != "" {
				spice = fmt.Sprintf("port=%d,addr=127.0.0.1,password=%s", port, spec.Display.Password)
			}
			argv = append(argv, "-spice", spice)
		case "vnc":
			port := spec.Display.Port
			if port == 0 {
				port = 5900
			}
			if port < 5900 || port > 5999 {
				return nil, fmt.Errorf("qemu: vnc port %d must be between 5900 and 5999", port)
			}
			argv = append(argv, "-vnc", fmt.Sprintf("127.0.0.1:%d", port-5900))
		default:
			return nil, fmt.Errorf("qemu: unsupported display protocol %q", spec.Display.Protocol)
		}
	} else {
		argv = append(argv, "-display", "none")
	}

	if spec.PIDFile != "" {
		argv = append(argv, "-pidfile", spec.PIDFile)
	}
	argv = append(argv, "-qmp", "unix:"+spec.QMPPath+",server=on,wait=off")
	argv = append(argv, spec.Extra...)
	return argv, nil
}

// StateDir returns the per-VM QEMU state directory under a vmlet work dir.
func StateDir(workDir, vmID string) string {
	return filepath.Join(workDir, "qemu", vmID)
}
