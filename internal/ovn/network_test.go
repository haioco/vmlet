package ovn

import (
	"context"
	"testing"
)

func TestSanitize(t *testing.T) {
	cases := map[string]string{
		"customer-3":   "customer-3",
		"Customer_3":   "customer-3",
		"net one":      "net-one",
		"net--one":     "net-one",
		"tenant/infra": "tenant-infra",
		"":             "vm-default",
		"---":          "vm-default",
	}
	for in, want := range cases {
		if got := sanitize(in); got != want {
			t.Errorf("sanitize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTopologyNamesAreStableAndUnique(t *testing.T) {
	net := "Customer_3"
	vm, gw, router, lrp := VMSwitchName(net), GatewaySwitchName(net),
		GatewayRouterName(net), GatewayRouterPortName(net)

	want := map[string]string{
		vm:     "vm-customer-3",
		gw:     "gw-customer-3",
		router: "lr-customer-3",
		lrp:    "lrp-customer-3",
	}
	for got, expected := range want {
		if got != expected {
			t.Errorf("name = %q, want %q", got, expected)
		}
	}

	// All four names must differ so no switch collides with a router.
	seen := map[string]bool{}
	for _, name := range []string{vm, gw, router, lrp} {
		if seen[name] {
			t.Errorf("duplicate derived name %q", name)
		}
		seen[name] = true
	}
}

func TestTopologyFromNetworks_IsolatesNetworks(t *testing.T) {
	topology := TopologyFromNetworks([]NetworkDefinition{
		{Name: "alpha", CIDR: "10.0.1.0/24", GatewayIP: "10.0.1.1"},
		{Name: "beta", CIDR: "10.0.2.0/24", GatewayIP: "10.0.2.1"},
	})

	if len(topology.Routers) != 2 {
		t.Fatalf("routers = %d, want 2", len(topology.Routers))
	}

	// A network's switch only ever carries that network's external_id.
	byName := map[string]LogicalSwitchSpec{}
	for _, sw := range topology.Switches {
		byName[sw.Name] = sw
		if sw.ExternalIDs["vmlet-network"] == "" {
			t.Errorf("switch %q has no vmlet-network external id", sw.Name)
		}
		if sw.ExternalIDs["vmlet-managed"] != "true" {
			t.Errorf("switch %q is not marked vmlet-managed", sw.Name)
		}
	}

	alpha := byName[VMSwitchName("alpha")]
	if alpha.Name == "" {
		t.Fatalf("alpha VM switch missing")
	}
	for _, port := range alpha.Ports {
		if port.ExternalIDs["vmlet-network"] != "" && port.ExternalIDs["vmlet-network"] != "alpha" {
			t.Errorf("alpha switch carries port for network %q", port.ExternalIDs["vmlet-network"])
		}
	}
}

// The gateway must sit on the VM switch: that is the segment the guests and
// their DHCP reservation live on, so a gateway anywhere else is unreachable at
// L2. The gateway switch is the external side and carries the provider uplink.
func TestTopologyFromNetworks_RouterPortsPerNetwork(t *testing.T) {
	topology := TopologyFromNetworks([]NetworkDefinition{
		{Name: "alpha", CIDR: "10.0.1.0/24", GatewayIP: "10.0.1.1"},
	})

	found := false
	for _, sw := range topology.Switches {
		for _, port := range sw.Ports {
			if port.Type != PortTypeRouter {
				continue
			}
			if sw.Name != VMSwitchName("alpha") {
				t.Errorf("router-typed port %q is on %q, want the VM switch %q",
					port.Name, sw.Name, VMSwitchName("alpha"))
				continue
			}
			if port.Options["router-port"] != GatewayRouterPortName("alpha") {
				t.Errorf("port %q targets router port %q, want %q",
					port.Name, port.Options["router-port"], GatewayRouterPortName("alpha"))
			}
			if len(port.Addresses) != 1 || port.Addresses[0] != PortAddressRouter {
				t.Errorf("router-typed port addresses = %v, want [%q]", port.Addresses, PortAddressRouter)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("no router-typed port on the VM switch")
	}
}

// A switch port of type "router" names its peer by name, so the peer row has to
// exist in the same desired topology or the reference dangles and the port never
// binds. This is the property the old topology violated.
func TestTopologyFromNetworks_GatewayReferenceIsNotDangling(t *testing.T) {
	topology := TopologyFromNetworks([]NetworkDefinition{
		{Name: "alpha", CIDR: "10.0.1.0/24", GatewayIP: "10.0.1.1"},
	})

	lrps := map[string]LogicalRouterPortSpec{}
	for _, router := range topology.Routers {
		for _, port := range router.Ports {
			lrps[port.Name] = port
		}
	}

	checked := 0
	for _, sw := range topology.Switches {
		for _, port := range sw.Ports {
			if port.Type != PortTypeRouter {
				continue
			}
			peer, ok := lrps[port.Options["router-port"]]
			if !ok {
				t.Errorf("port %q references router port %q, which no router in the topology carries",
					port.Name, port.Options["router-port"])
				continue
			}
			if len(peer.Networks) != 1 || peer.Networks[0] != "10.0.1.1/24" {
				t.Errorf("router port networks = %v, want [10.0.1.1/24]", peer.Networks)
			}
			if peer.MAC != GatewayRouterMAC {
				t.Errorf("router port MAC = %q, want %q", peer.MAC, GatewayRouterMAC)
			}
			checked++
		}
	}
	if checked == 0 {
		t.Fatal("no router-typed ports to check")
	}
}

func TestTopologyFromNetworks_SkipsUnnamed(t *testing.T) {
	topology := TopologyFromNetworks([]NetworkDefinition{
		{Name: "", CIDR: "10.0.0.0/24"},
	})
	if len(topology.Switches) != 0 || len(topology.Routers) != 0 {
		t.Fatalf("expected an empty topology, got %+v", topology)
	}
}

func TestGatewayAddress(t *testing.T) {
	cases := map[string]string{
		"10.0.0.1":    "10.0.0.1/24",
		"10.0.0.1/24": "10.0.0.1/24",
		"":            "",
	}
	for in, want := range cases {
		if got := gatewayAddress(in); got != want {
			t.Errorf("gatewayAddress(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTopologyFromVMState_PlacesVMsOnTheirNetwork(t *testing.T) {
	topology := TopologyFromVMState(
		[]NetworkDefinition{
			{Name: "alpha", CIDR: "10.0.1.0/24", GatewayIP: "10.0.1.1"},
			{Name: "beta", CIDR: "10.0.2.0/24", GatewayIP: "10.0.2.1"},
		},
		[]VMDefinition{
			{ID: "vm-a", Network: "alpha", MAC: "02:fc:00:00:00:01", IP: "10.0.1.10"},
			{ID: "vm-b", Network: "beta", MAC: "02:fc:00:00:00:02", IP: "10.0.2.10"},
		},
	)

	byName := map[string]LogicalSwitchSpec{}
	for _, sw := range topology.Switches {
		byName[sw.Name] = sw
	}

	// The switch carries the subnet's gateway as well as the VM's port.
	alphaPorts := byName[VMSwitchName("alpha")].Ports
	if len(alphaPorts) != 2 {
		t.Fatalf("alpha switch ports = %d, want 2 (gateway + VM)", len(alphaPorts))
	}
	vmPort := alphaPorts[0]
	for _, port := range alphaPorts {
		if port.Name == "fc-port-vm-a" {
			vmPort = port
		}
	}
	alphaPorts = []LogicalPortSpec{vmPort}
	if len(alphaPorts[0].Addresses) != 1 || alphaPorts[0].Addresses[0] != "02:fc:00:00:00:01 10.0.1.10" {
		t.Errorf("addresses = %v, want [02:fc:00:00:00:01 10.0.1.10]", alphaPorts[0].Addresses)
	}
	if alphaPorts[0].ExternalIDs["vmlet-vm"] != "vm-a" {
		t.Errorf("vm external id = %q, want vm-a", alphaPorts[0].ExternalIDs["vmlet-vm"])
	}

	betaPorts := byName[VMSwitchName("beta")].Ports
	betaVMFound := false
	for _, port := range betaPorts {
		if port.ExternalIDs["vmlet-vm"] == "vm-b" {
			betaVMFound = true
		}
	}
	if !betaVMFound {
		t.Fatalf("beta ports = %+v, want the vm-b port", betaPorts)
	}

	// The beta VM must not appear on alpha's switch (isolation).
	for _, port := range alphaPorts {
		if port.ExternalIDs["vmlet-vm"] == "vm-b" {
			t.Error("vm-b leaked onto the alpha switch")
		}
	}
}

func TestTopologyFromVMState_VMOnUnknownNetworkIgnored(t *testing.T) {
	topology := TopologyFromVMState(
		[]NetworkDefinition{{Name: "alpha", CIDR: "10.0.1.0/24", GatewayIP: "10.0.1.1"}},
		[]VMDefinition{{ID: "vm-x", Network: "does-not-exist", MAC: "02:fc:00:00:00:09"}},
	)

	for _, sw := range topology.Switches {
		if sw.Name == VMSwitchName("does-not-exist") {
			t.Error("a switch was created for an unknown network")
		}
		for _, port := range sw.Ports {
			if port.ExternalIDs["vmlet-vm"] == "vm-x" {
				t.Errorf("vm-x was placed on switch %q", sw.Name)
			}
		}
	}
}

func TestReconcileTopology_TwoNetworksAreRouted(t *testing.T) {
	c, stop := startTestNB(t)
	defer stop()
	ctx := context.Background()

	desired := TopologyFromNetworks([]NetworkDefinition{
		{Name: "alpha", CIDR: "10.0.1.0/24", GatewayIP: "10.0.1.1"},
		{Name: "beta", CIDR: "10.0.2.0/24", GatewayIP: "10.0.2.1"},
	})

	if _, err := c.ReconcileTopology(ctx, desired); err != nil {
		t.Fatalf("ReconcileTopology: %v", err)
	}

	switches, err := c.ListSwitches(ctx)
	if err != nil {
		t.Fatalf("ListSwitches: %v", err)
	}
	if len(switches) != 4 {
		t.Fatalf("switches = %d, want 4 (vm+gw per network)", len(switches))
	}

	routers, err := c.ListRouters(ctx)
	if err != nil {
		t.Fatalf("ListRouters: %v", err)
	}
	if len(routers) != 2 {
		t.Fatalf("routers = %d, want 2", len(routers))
	}

	// Idempotent: applying the same topology again changes nothing.
	second, err := c.ReconcileTopology(ctx, desired)
	if err != nil {
		t.Fatalf("second ReconcileTopology: %v", err)
	}
	if second.Created != 0 || second.Deleted != 0 {
		t.Fatalf("second reconcile changed state: %+v", second)
	}
}

// Two subnets in one VPC share a router and its gateway switch, but each has
// its own L2 segment and its own directly-connected router port.
func TestTopologyFromNetworks_MultipleSubnets(t *testing.T) {
	topology := TopologyFromNetworks([]NetworkDefinition{
		{Name: "alpha", CIDR: "10.0.0.0/24", GatewayIP: "10.0.0.1"},
		{Name: "alpha", SubnetID: "backend", CIDR: "10.91.0.0/24", GatewayIP: "10.91.0.1"},
	})

	if len(topology.Routers) != 1 {
		t.Fatalf("routers = %d, want one shared VPC router", len(topology.Routers))
	}
	if got := len(topology.Routers[0].Ports); got != 2 {
		t.Fatalf("router ports = %d, want 2 (one per subnet)", got)
	}
	if topology.Routers[0].Ports[0].Name != GatewayRouterPortName("alpha") {
		t.Errorf("primary router port = %q", topology.Routers[0].Ports[0].Name)
	}
	if want := GatewayRouterPortNameForSubnet("alpha", "backend"); topology.Routers[0].Ports[1].Name != want {
		t.Errorf("subnet router port = %q, want %q", topology.Routers[0].Ports[1].Name, want)
	}

	switches := map[string]LogicalSwitchSpec{}
	for _, sw := range topology.Switches {
		switches[sw.Name] = sw
	}
	if len(switches) != 3 {
		t.Fatalf("switches = %d, want gateway + two VM switches", len(switches))
	}
	if _, ok := switches[VMSwitchName("alpha")]; !ok {
		t.Errorf("primary VM switch missing")
	}
	if _, ok := switches[VMSwitchNameForSubnet("alpha", "backend")]; !ok {
		t.Errorf("subnet VM switch missing")
	}
	if _, ok := switches[GatewaySwitchName("alpha")]; !ok {
		t.Errorf("shared gateway switch missing")
	}
}

// A VM on a secondary subnet is placed on that subnet's switch, not the
// primary one.
func TestTopologyFromVMState_PlacesVMsOnTheirSubnet(t *testing.T) {
	topology := TopologyFromVMState(
		[]NetworkDefinition{
			{Name: "alpha", CIDR: "10.0.0.0/24", GatewayIP: "10.0.0.1"},
			{Name: "alpha", SubnetID: "backend", CIDR: "10.91.0.0/24", GatewayIP: "10.91.0.1"},
		},
		[]VMDefinition{{ID: "vm-b", Network: "alpha", SubnetID: "backend", MAC: "02:fc:00:00:00:0b", IP: "10.91.0.10"}},
	)

	for _, sw := range topology.Switches {
		if sw.Name != VMSwitchNameForSubnet("alpha", "backend") {
			continue
		}
		found := false
		for _, port := range sw.Ports {
			if port.Name == ovnPortName("vm-b") {
				found = true
			}
		}
		if !found {
			t.Errorf("vm-b not on its subnet switch; ports = %+v", sw.Ports)
		}
		return
	}
	t.Fatal("subnet VM switch not found")
}
