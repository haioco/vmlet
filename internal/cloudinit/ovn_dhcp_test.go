package cloudinit

import (
	"strings"
	"testing"
)

// An overlay guest must take its address and its gateway from the network's
// DHCP server. The previous static config named the host's NAT gateway, which
// does not exist on the overlay, so the guest ended up with a connected subnet
// and no default route — reachable from its neighbours, unreachable from
// anywhere else, including through its own floating IP.
func TestOVNGuestUsesDHCPNotTheNATGateway(t *testing.T) {
	cfg := &Config{
		Hostname:   "vm-1",
		StaticIP:   "10.90.0.3",
		Gateway:    "192.168.100.1",
		MACAddress: "02:fc:76:27:B2:DC",
		Distro:     "ubuntu",
		UseDHCP:    true,
	}

	out := generateNetworkConfig(cfg)

	if !strings.Contains(out, "dhcp4: true") {
		t.Errorf("network-config does not enable DHCP:\n%s", out)
	}
	if strings.Contains(out, "192.168.100.1") {
		t.Errorf("network-config still names the host's NAT gateway:\n%s", out)
	}
	if strings.Contains(out, "gateway4:") {
		t.Errorf("network-config asserts a gateway instead of taking it from DHCP:\n%s", out)
	}
	if strings.Contains(out, "10.90.0.3/24") {
		t.Errorf("network-config pins a static address the overlay should allocate:\n%s", out)
	}
	if !strings.Contains(out, "macaddress: 02:fc:76:27:B2:DC") {
		t.Errorf("network-config lost the MAC match, so the guest may not name eth0:\n%s", out)
	}
}

// The bridge/NAT modes keep their static configuration: only the overlay
// defers to DHCP.
func TestBridgeGuestKeepsStaticConfig(t *testing.T) {
	cfg := &Config{
		Hostname: "vm-1",
		StaticIP: "192.168.100.10",
		Gateway:  "192.168.100.1",
		Distro:   "ubuntu",
	}
	out := generateNetworkConfig(cfg)
	if strings.Contains(out, "dhcp4: true") {
		t.Errorf("bridge guest was switched to DHCP:\n%s", out)
	}
	if !strings.Contains(out, "gateway4: 192.168.100.1") {
		t.Errorf("bridge guest lost its gateway:\n%s", out)
	}
}
