package qemu

import (
	"strings"
	"testing"
)

func TestBuildArgvRawQEMU(t *testing.T) {
	argv, err := BuildArgv(Spec{
		ID:        "vm-1234",
		VCPUs:     4,
		MemoryMB:  8192,
		DiskPath:  "/dev/zvol/default/vmlet-microvms/vm-1234",
		TAP:       "tap1234",
		MAC:       "52:54:00:12:34:56",
		QMPPath:   "/run/vmlet-qemu/vm-1234.qmp",
		PIDFile:   "/run/vmlet-qemu/vm-1234.pid",
		SerialLog: "/opt/vmlet/data/qemu/vm-1234/serial.log",
		Firmware:  "uefi",
		OVMFCode:  "/usr/share/OVMF/OVMF_CODE_4M.fd",
		OVMFVars:  "/opt/vmlet/data/qemu/vm-1234/OVMF_VARS.fd",
		Display:   &Display{Protocol: "spice", Port: 5901, Password: "secret"},
	})
	if err != nil {
		t.Fatalf("BuildArgv: %v", err)
	}
	joined := strings.Join(argv, " ")
	for _, want := range []string{
		"qemu-system-x86_64",
		"-machine q35,accel=kvm,kernel-irqchip=split",
		"hv_relaxed=on",
		"-smp sockets=1,cores=4,threads=1",
		"-drive if=pflash,format=raw,readonly=on,file=/usr/share/OVMF/OVMF_CODE_4M.fd",
		"file=/dev/zvol/default/vmlet-microvms/vm-1234,if=none,id=disk0,format=raw,cache=none,aio=io_uring,discard=unmap",
		"-netdev tap,id=net0,ifname=tap1234,script=no,downscript=no,vhost=on,queues=4",
		"mac=52:54:00:12:34:56",
		"-spice port=5901,addr=127.0.0.1,password=secret",
		"-qmp unix:/run/vmlet-qemu/vm-1234.qmp,server=on,wait=off",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("argv missing %q\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "-display none") {
		t.Error("SPICE VM must not disable the display")
	}
}

func TestBuildArgvValidates(t *testing.T) {
	cases := []Spec{
		{},
		{ID: "vm-1", MemoryMB: 1024, DiskPath: "/d", QMPPath: "/q"},
		{ID: "vm-1", VCPUs: 1, MemoryMB: 64, DiskPath: "/d", QMPPath: "/q"},
		{ID: "vm-1", VCPUs: 1, MemoryMB: 1024, QMPPath: "/q"},
		{ID: "vm-1", VCPUs: 1, MemoryMB: 1024, DiskPath: "/d", QMPPath: "/q", DiskFormat: "qcow2"},
		{ID: "vm-1", VCPUs: 1, MemoryMB: 1024, DiskPath: "/d", QMPPath: "/q", Firmware: "uefi"},
	}
	for i, spec := range cases {
		if _, err := BuildArgv(spec); err == nil {
			t.Errorf("case %d: BuildArgv() = nil, want error", i)
		}
	}
}

func TestBuildArgvInstallMedia(t *testing.T) {
	argv, err := BuildArgv(Spec{
		ID:        "vm-1",
		VCPUs:     2,
		MemoryMB:  4096,
		DiskPath:  "/dev/zvol/p/vm-1",
		QMPPath:   "/run/q",
		ISOs:      []string{"/isos/windows.iso", "/isos/virtio-win.iso"},
		BootOrder: "dc",
	})
	if err != nil {
		t.Fatalf("BuildArgv: %v", err)
	}
	joined := strings.Join(argv, " ")
	for _, want := range []string{
		"-drive file=/isos/windows.iso,media=cdrom,readonly=on",
		"-drive file=/isos/virtio-win.iso,media=cdrom,readonly=on",
		"-boot order=dc",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("argv missing %q\n%s", want, joined)
		}
	}
}

func TestBuildArgvRejectsBadDisplay(t *testing.T) {
	base := Spec{ID: "vm-1", VCPUs: 1, MemoryMB: 1024, DiskPath: "/d", QMPPath: "/q"}
	for _, display := range []*Display{
		{Protocol: "rdp"},
		{Protocol: "vnc", Port: 6000},
		{Protocol: "spice", Password: "a,b"},
	} {
		spec := base
		spec.Display = display
		if _, err := BuildArgv(spec); err == nil {
			t.Errorf("display %+v: BuildArgv() = nil, want error", display)
		}
	}
}

func TestBuildArgvBIOSDefaults(t *testing.T) {
	argv, err := BuildArgv(Spec{
		ID:       "vm-1",
		VCPUs:    1,
		MemoryMB: 1024,
		DiskPath: "/dev/zvol/p/vm-1",
		QMPPath:  "/run/q",
	})
	if err != nil {
		t.Fatalf("BuildArgv: %v", err)
	}
	joined := strings.Join(argv, " ")
	if !strings.Contains(joined, "-display none") {
		t.Error("headless BIOS VM should disable the display")
	}
	if strings.Contains(joined, "if=pflash") {
		t.Error("BIOS VM must not use pflash")
	}
}

func TestRenderUnit(t *testing.T) {
	unit, err := RenderUnit("/opt/vmlet/data/qemu", "/usr/local/bin/vmlet-qemu-run")
	if err != nil {
		t.Fatalf("RenderUnit: %v", err)
	}
	if !strings.Contains(unit, ManagedMarker) {
		t.Error("unit is missing the vmlet marker")
	}
	if !strings.Contains(unit, "Environment=VMLET_QEMU_STATE_ROOT=/opt/vmlet/data/qemu") {
		t.Error("unit is missing the state root")
	}
	if !strings.Contains(unit, "ExecStart=/usr/local/bin/vmlet-qemu-run %i") {
		t.Error("unit is missing the runner")
	}
}
