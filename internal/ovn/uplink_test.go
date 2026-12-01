package ovn

import (
	"context"
	"testing"
)

// seedGatewayTopology creates the router and gateway switch an uplink attaches
// to, so the test exercises only the uplink code.
func seedGatewayTopology(t *testing.T, c *Client, network string) {
	t.Helper()
	ctx := context.Background()

	router := &LogicalRouter{Name: GatewayRouterName(network)}
	ops, err := c.api.Create(router)
	if err != nil {
		t.Fatalf("building router: %v", err)
	}
	if _, err := c.api.Transact(ctx, ops...); err != nil {
		t.Fatalf("seeding router: %v", err)
	}
	gw := &LogicalSwitch{Name: GatewaySwitchName(network)}
	ops, err = c.api.Create(gw)
	if err != nil {
		t.Fatalf("building gateway switch: %v", err)
	}
	if _, err := c.api.Transact(ctx, ops...); err != nil {
		t.Fatalf("seeding gateway switch: %v", err)
	}
}

func TestEnsureUplink_CreatesHAGatewayNotPinnedChassis(t *testing.T) {
	c, stop := startTestNB(t)
	defer stop()
	ctx := context.Background()

	seedGatewayTopology(t, c, "alpha")

	// Seed the old pin so the test also covers the migration path.
	routers, err := c.ListRouters(ctx)
	if err != nil {
		t.Fatalf("ListRouters: %v", err)
	}
	pinned := routers[0]
	pinned.Options = map[string]string{"chassis": "old-chassis"}
	pinRouter(t, c, &pinned)

	spec := UplinkSpec{
		Network:        "alpha",
		ProviderBridge: "br-ex",
		RouterIP:       "10.130.146.240/24",
		GatewayIP:      "10.130.146.1",
		Gateways: []GatewayChassisSpec{
			{Name: "chassis-a", Priority: 100},
			{Name: "chassis-b", Priority: 90},
		},
	}
	if err := c.EnsureUplink(ctx, spec); err != nil {
		t.Fatalf("EnsureUplink: %v", err)
	}

	group := findHAChassisGroup(t, c, HAChassisGroupName("alpha"))
	members := haChassisByUUID(t, c, group.HAChassis)
	if len(members) != 2 {
		t.Fatalf("group has %d members, want 2", len(members))
	}
	if members["chassis-a"] != 100 || members["chassis-b"] != 90 {
		t.Errorf("priorities = %v, want chassis-a=100 chassis-b=90", members)
	}

	lrp, err := c.routerPortByName(ctx, ExternalRouterPortName("alpha"))
	if err != nil {
		t.Fatalf("routerPortByName: %v", err)
	}
	if lrp == nil {
		t.Fatal("external router port was not created")
	}
	if lrp.HAChassisGroup == nil || *lrp.HAChassisGroup != group.UUID {
		t.Errorf("ha_chassis_group = %v, want %s", lrp.HAChassisGroup, group.UUID)
	}

	routers, err = c.ListRouters(ctx)
	if err != nil {
		t.Fatalf("ListRouters: %v", err)
	}
	if got := routers[0].Options["chassis"]; got != "" {
		t.Errorf("router still pinned with options:chassis = %q; the HA group would be ignored", got)
	}
}

func TestEnsureUplink_UpdatesHAGroupMembership(t *testing.T) {
	c, stop := startTestNB(t)
	defer stop()
	ctx := context.Background()

	seedGatewayTopology(t, c, "alpha")
	spec := UplinkSpec{
		Network:        "alpha",
		ProviderBridge: "br-ex",
		RouterIP:       "10.130.146.240/24",
		GatewayIP:      "10.130.146.1",
		Gateways: []GatewayChassisSpec{
			{Name: "chassis-a", Priority: 100},
			{Name: "chassis-b", Priority: 90},
		},
	}
	if err := c.EnsureUplink(ctx, spec); err != nil {
		t.Fatalf("first EnsureUplink: %v", err)
	}

	// chassis-b leaves the cluster and chassis-c joins; the group must follow,
	// and the old row must not linger as a phantom candidate.
	spec.Gateways = []GatewayChassisSpec{
		{Name: "chassis-a", Priority: 100},
		{Name: "chassis-c", Priority: 80},
	}
	if err := c.EnsureUplink(ctx, spec); err != nil {
		t.Fatalf("second EnsureUplink: %v", err)
	}

	group := findHAChassisGroup(t, c, HAChassisGroupName("alpha"))
	members := haChassisByUUID(t, c, group.HAChassis)
	if len(members) != 2 {
		t.Fatalf("group has %d members, want 2: %v", len(members), members)
	}
	if _, ok := members["chassis-b"]; ok {
		t.Error("chassis-b is still in the group after being removed")
	}
	if members["chassis-c"] != 80 {
		t.Errorf("chassis-c priority = %d, want 80", members["chassis-c"])
	}

	var all []HAChassis
	if err := c.api.List(ctx, &all); err != nil {
		t.Fatalf("listing HA chassis: %v", err)
	}
	if len(all) != 2 {
		t.Errorf("%d HA_Chassis rows remain, want 2 (the stale member must be deleted)", len(all))
	}
}

func pinRouter(t *testing.T, c *Client, router *LogicalRouter) {
	t.Helper()
	ops, err := c.api.Where(router).Update(router, &router.Options)
	if err != nil {
		t.Fatalf("building router update: %v", err)
	}
	if err := c.transact(context.Background(), ops, "pin router"); err != nil {
		t.Fatalf("pinning router: %v", err)
	}
}

func findHAChassisGroup(t *testing.T, c *Client, name string) HAChassisGroup {
	t.Helper()
	var groups []HAChassisGroup
	if err := c.api.List(context.Background(), &groups); err != nil {
		t.Fatalf("listing HA chassis groups: %v", err)
	}
	for _, g := range groups {
		if g.Name == name {
			return g
		}
	}
	t.Fatalf("HA chassis group %q not found", name)
	return HAChassisGroup{}
}

func haChassisByUUID(t *testing.T, c *Client, uuids []string) map[string]int {
	t.Helper()
	var all []HAChassis
	if err := c.api.List(context.Background(), &all); err != nil {
		t.Fatalf("listing HA chassis: %v", err)
	}
	want := make(map[string]bool, len(uuids))
	for _, u := range uuids {
		want[u] = true
	}
	out := map[string]int{}
	for _, row := range all {
		if want[row.UUID] {
			out[row.ChassisName] = row.Priority
		}
	}
	return out
}
