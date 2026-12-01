package ovn

import (
	"context"
	"fmt"
	"sort"

	"github.com/ovn-org/libovsdb/ovsdb"
)

// GatewayExternalRouterMAC is the MAC of a router's external port. It must
// differ from GatewayRouterMAC: two ports of one router sharing a MAC makes the
// ARP responder answer for both segments with the same source.
const GatewayExternalRouterMAC = "00:00:00:00:ff:02"

// GatewayChassisSpec is one chassis eligible to host a network's gateway.
// Higher priority is preferred; OVN falls back to the next one when the active
// chassis fails.
type GatewayChassisSpec struct {
	Name     string
	Priority int
}

// UplinkSpec describes how a network reaches the outside world. A network with
// no uplink is isolated: its VMs talk to each other and to their gateway, and
// nowhere else. That is the default, and it is what makes "no internet until a
// floating IP is attached" a property of the configuration rather than an
// accident of a missing route.
type UplinkSpec struct {
	// Network is the vmlet network name.
	Network string
	// ProviderBridge is the OVS bridge the localnet port patches into. The host
	// must have mapped it with external_ids:ovn-bridge-mappings, or the
	// localnet port is created and never forwards a packet.
	ProviderBridge string
	// RouterIP is the router's own address on the external subnet, with prefix
	// (e.g. "10.130.146.240/24").
	RouterIP string
	// GatewayIP is the next hop on the external subnet (e.g. "10.130.146.1").
	GatewayIP string
	// Chassis is a single gateway chassis. It is kept for configurations that
	// predate HA; Gateways supersedes it when both are set.
	Chassis string
	// Gateways is the HA set. The gateway moves between these chassis when the
	// active one fails, instead of being pinned to one host.
	Gateways []GatewayChassisSpec
	// RouterMAC is the external port's MAC. Empty means the default. It must be
	// unique per network on a shared provider segment, or two routers answer
	// ARP for each other's addresses.
	RouterMAC string
}

// routerMAC returns the external port MAC, defaulting when unset.
func (s UplinkSpec) routerMAC() string {
	if s.RouterMAC != "" {
		return s.RouterMAC
	}
	return GatewayExternalRouterMAC
}

// gatewayChassis normalises the legacy single chassis and the HA list into one
// ordered, deduplicated set. Unset priorities are assigned so the caller's
// order is the failover order.
func (s UplinkSpec) gatewayChassis() []GatewayChassisSpec {
	gateways := append([]GatewayChassisSpec(nil), s.Gateways...)
	if len(gateways) == 0 && s.Chassis != "" {
		gateways = []GatewayChassisSpec{{Name: s.Chassis}}
	}

	seen := make(map[string]bool, len(gateways))
	out := make([]GatewayChassisSpec, 0, len(gateways))
	for _, g := range gateways {
		if g.Name == "" || seen[g.Name] {
			continue
		}
		seen[g.Name] = true
		out = append(out, g)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Priority > out[j].Priority
	})
	for i := range out {
		if out[i].Priority <= 0 {
			out[i].Priority = 100 - i*10
		}
	}
	return out
}

// ExternalRouterPortName is the router port facing the provider network.
func ExternalRouterPortName(networkName string) string {
	return GatewayRouterPortName(networkName) + "-ext"
}

// LocalnetPortName is the switch port that patches into the provider bridge.
func LocalnetPortName(networkName string) string {
	return sanitize("ln-" + networkName)
}

// ExternalSwitchPortName is the switch-side half of the external router port.
func ExternalSwitchPortName(networkName string) string {
	return sanitize("lsp-" + networkName + "-ext")
}

// HAChassisGroupName is the stable name of a network's gateway chassis group.
func HAChassisGroupName(networkName string) string {
	return sanitize("vmlet-gw-" + networkName)
}

// EnsureUplink creates the external half of a network's topology: the router's
// external port, the switch port that references it, the localnet port onto the
// provider bridge, the default route out, and the HA chassis group that makes
// NAT work and survives losing a node. Every step is idempotent, so this is safe
// to call on every startup.
func (c *Client) EnsureUplink(ctx context.Context, spec UplinkSpec) error {
	if spec.Network == "" || spec.ProviderBridge == "" || spec.RouterIP == "" || spec.GatewayIP == "" {
		return fmt.Errorf("ovn: uplink needs a network, provider bridge, router address and next hop")
	}
	gateways := spec.gatewayChassis()
	if len(gateways) == 0 {
		return fmt.Errorf("ovn: uplink needs at least one gateway chassis")
	}

	routers, err := c.ListRouters(ctx)
	if err != nil {
		return err
	}
	var router *LogicalRouter
	for i := range routers {
		if routers[i].Name == GatewayRouterName(spec.Network) {
			router = &routers[i]
			break
		}
	}
	if router == nil {
		return fmt.Errorf("ovn: logical router %q does not exist", GatewayRouterName(spec.Network))
	}

	groupUUID, err := c.ensureHAChassisGroup(ctx, spec.Network, gateways)
	if err != nil {
		return err
	}

	lrpName := ExternalRouterPortName(spec.Network)
	existing, err := c.routerPortByName(ctx, lrpName)
	if err != nil {
		return err
	}
	if existing == nil {
		lrp := &LogicalRouterPort{
			UUID:           namedRef("lrp", lrpName),
			Name:           lrpName,
			Networks:       []string{spec.RouterIP},
			MAC:            spec.routerMAC(),
			HAChassisGroup: &groupUUID,
			ExternalIDs: map[string]string{
				"vmlet-managed": "true",
				"vmlet-network": spec.Network,
				"vmlet-role":    "uplink",
			},
		}
		createOps, err := c.api.Create(lrp)
		if err != nil {
			return fmt.Errorf("ovn: cannot build create op for external router port: %w", err)
		}
		refOps, err := mutateRouterPortsAdd(c.api, router.UUID, lrp.UUID)
		if err != nil {
			return err
		}
		if err := c.transact(ctx, append(createOps, refOps...), "create external router port"); err != nil {
			return err
		}
	} else {
		sameGroup := existing.HAChassisGroup != nil && *existing.HAChassisGroup == groupUUID
		if len(existing.Networks) != 1 || existing.Networks[0] != spec.RouterIP || existing.MAC != spec.routerMAC() || !sameGroup {
			target := &LogicalRouterPort{
				UUID:           existing.UUID,
				Networks:       []string{spec.RouterIP},
				MAC:            spec.routerMAC(),
				HAChassisGroup: &groupUUID,
			}
			ops, err := c.api.Where(existing).Update(target, &target.Networks, &target.MAC, &target.HAChassisGroup)
			if err != nil {
				return err
			}
			if err := c.transact(ctx, ops, "update external router port"); err != nil {
				return err
			}
		}
	}

	// A router pinned with options:chassis ignores the HA group, so clear the
	// pin once the group is in place. This is also the migration path from the
	// single-chassis topology.
	if err := c.clearGatewayChassisPin(ctx, router); err != nil {
		return err
	}

	// Switch side of the external router port.
	if err := c.EnsureLogicalSwitchPort(ctx, GatewaySwitchName(spec.Network), LogicalPortSpec{
		Name:      ExternalSwitchPortName(spec.Network),
		Type:      PortTypeRouter,
		Addresses: []string{PortAddressRouter},
		Options:   map[string]string{"router-port": lrpName},
		ExternalIDs: map[string]string{
			"vmlet-managed": "true",
			"vmlet-network": spec.Network,
			"vmlet-role":    "uplink",
		},
	}); err != nil {
		return err
	}

	// The localnet port is what physically connects the gateway switch to the
	// provider bridge. Its addresses are "unknown" by definition: it is not an
	// endpoint, it is a patch to a real L2 segment.
	if err := c.EnsureLogicalSwitchPort(ctx, GatewaySwitchName(spec.Network), LogicalPortSpec{
		Name:      LocalnetPortName(spec.Network),
		Type:      PortTypeLocalnet,
		Addresses: []string{"unknown"},
		Options:   map[string]string{"network_name": spec.ProviderBridge},
		ExternalIDs: map[string]string{
			"vmlet-managed": "true",
			"vmlet-network": spec.Network,
			"vmlet-role":    "uplink",
		},
	}); err != nil {
		return err
	}

	return c.ensureDefaultRoute(ctx, router, spec)
}

// ensureHAChassisGroup makes the network's chassis group match the desired set
// and returns its UUID. Membership is explicit rather than "every chassis in
// the database": a node that joins the OVN control plane is not automatically
// allowed to carry a customer's external traffic.
func (c *Client) ensureHAChassisGroup(ctx context.Context, network string, gateways []GatewayChassisSpec) (string, error) {
	name := HAChassisGroupName(network)

	var groups []HAChassisGroup
	if err := c.api.List(ctx, &groups); err != nil {
		return "", fmt.Errorf("ovn: listing HA chassis groups: %w", err)
	}
	var group *HAChassisGroup
	for i := range groups {
		if groups[i].Name == name {
			group = &groups[i]
			break
		}
	}

	var all []HAChassis
	if err := c.api.List(ctx, &all); err != nil {
		return "", fmt.Errorf("ovn: listing HA chassis: %w", err)
	}
	existing := make(map[string]HAChassis, len(all))
	for _, row := range all {
		if row.ExternalIDs["vmlet-network"] == network {
			existing[row.ChassisName] = row
		}
	}

	// Create missing members, correct priorities and point the group at them in
	// ONE transaction. HA_Chassis is not a root table, so a member created in a
	// separate transaction would be garbage-collected before the group could
	// reference it (and a member removed from the group is collected likewise).
	var ops []ovsdb.Operation
	refs := make([]string, 0, len(gateways))
	for _, g := range gateways {
		row, ok := existing[g.Name]
		if !ok {
			uuid := namedRef("hac", network+"-"+g.Name)
			refs = append(refs, uuid)
			row := &HAChassis{
				UUID:        uuid,
				ChassisName: g.Name,
				Priority:    g.Priority,
				ExternalIDs: map[string]string{
					"vmlet-managed": "true",
					"vmlet-network": network,
					"vmlet-role":    "gateway-chassis",
				},
			}
			createOps, err := c.api.Create(row)
			if err != nil {
				return "", fmt.Errorf("ovn: cannot build create op for HA chassis %q: %w", g.Name, err)
			}
			ops = append(ops, createOps...)
			continue
		}
		refs = append(refs, row.UUID)
		if row.Priority == g.Priority {
			continue
		}
		target := &HAChassis{UUID: row.UUID, Priority: g.Priority}
		updateOps, err := c.api.Where(&HAChassis{UUID: row.UUID}).Update(target, &target.Priority)
		if err != nil {
			return "", fmt.Errorf("ovn: cannot build update op for HA chassis %q: %w", g.Name, err)
		}
		ops = append(ops, updateOps...)
	}

	if group == nil {
		group := &HAChassisGroup{
			UUID:      namedRef("hacg", network),
			Name:      name,
			HAChassis: refs,
			ExternalIDs: map[string]string{
				"vmlet-managed": "true",
				"vmlet-network": network,
				"vmlet-role":    "gateway-chassis-group",
			},
		}
		createOps, err := c.api.Create(group)
		if err != nil {
			return "", fmt.Errorf("ovn: cannot build create op for HA chassis group: %w", err)
		}
		ops = append(ops, createOps...)
	} else if !sameStringSet(group.HAChassis, refs) {
		target := &HAChassisGroup{UUID: group.UUID, HAChassis: refs}
		updateOps, err := c.api.Where(group).Update(target, &target.HAChassis)
		if err != nil {
			return "", fmt.Errorf("ovn: cannot build update op for HA chassis group: %w", err)
		}
		ops = append(ops, updateOps...)
	}
	if err := c.transact(ctx, ops, "reconcile HA chassis group"); err != nil {
		return "", err
	}

	// Remove members that are no longer wanted. They are unreferenced once the
	// group update above commits, so this cannot leave a dangling pointer.
	desired := make(map[string]bool, len(gateways))
	for _, g := range gateways {
		desired[g.Name] = true
	}
	var dropOps []ovsdb.Operation
	for name, row := range existing {
		if desired[name] {
			continue
		}
		deleteOps, err := c.api.Where(&HAChassis{UUID: row.UUID}).Delete()
		if err != nil {
			return "", fmt.Errorf("ovn: cannot build delete op for stale HA chassis %q: %w", name, err)
		}
		dropOps = append(dropOps, deleteOps...)
	}
	if err := c.transact(ctx, dropOps, "drop stale HA chassis members"); err != nil {
		return "", err
	}

	groups = nil
	if err := c.api.List(ctx, &groups); err != nil {
		return "", fmt.Errorf("ovn: listing HA chassis groups: %w", err)
	}
	for i := range groups {
		if groups[i].Name == name {
			return groups[i].UUID, nil
		}
	}
	return "", fmt.Errorf("ovn: HA chassis group %q vanished after it was written", name)
}

// sameStringSet reports whether two UUID lists contain the same members,
// ignoring order.
func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]bool, len(a))
	for _, v := range a {
		seen[v] = true
	}
	for _, v := range b {
		if !seen[v] {
			return false
		}
	}
	return true
}

// clearGatewayChassisPin removes options:chassis so the HA group takes effect.
func (c *Client) clearGatewayChassisPin(ctx context.Context, router *LogicalRouter) error {
	if _, ok := router.Options["chassis"]; !ok {
		return nil
	}
	options := map[string]string{}
	for k, v := range router.Options {
		if k == "chassis" {
			continue
		}
		options[k] = v
	}
	target := &LogicalRouter{UUID: router.UUID, Options: options}
	ops, err := c.api.Where(router).Update(target, &target.Options)
	if err != nil {
		return fmt.Errorf("ovn: cannot clear the pinned gateway chassis: %w", err)
	}
	return c.transact(ctx, ops, "clear the pinned gateway chassis")
}

// ensureDefaultRoute points the router at the provider network's next hop.
func (c *Client) ensureDefaultRoute(ctx context.Context, router *LogicalRouter, spec UplinkSpec) error {
	routes, err := c.ListStaticRoutes(ctx)
	if err != nil {
		return err
	}
	for _, r := range routes {
		if r.IPPrefix == "0.0.0.0/0" && r.Nexthop == spec.GatewayIP &&
			containsString(router.StaticRoutes, r.UUID) {
			return nil
		}
	}

	route := &StaticRoute{
		UUID:     namedRef("route", fmt.Sprintf("%s-default", spec.Network)),
		IPPrefix: "0.0.0.0/0",
		Nexthop:  spec.GatewayIP,
		ExternalIDs: map[string]string{
			"vmlet-managed": "true",
			"vmlet-network": spec.Network,
			"vmlet-role":    "uplink",
		},
	}
	createOps, err := c.api.Create(route)
	if err != nil {
		return fmt.Errorf("ovn: cannot build create op for the default route: %w", err)
	}
	refOps, err := mutateRouterStaticRoutesAdd(c.api, router.UUID, route.UUID)
	if err != nil {
		return err
	}
	return c.transact(ctx, append(createOps, refOps...), "create the default route")
}

// DropUplink removes the external half of a network's topology, returning it to
// an isolated segment. The router and its internal port are left alone, so the
// VMs keep their east-west connectivity.
func (c *Client) DropUplink(ctx context.Context, networkName string) error {
	for _, name := range []string{LocalnetPortName(networkName), ExternalSwitchPortName(networkName)} {
		if err := c.DeleteLogicalSwitchPort(ctx, name); err != nil {
			return err
		}
	}
	return nil
}
