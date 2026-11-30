package ovn

import (
	"context"
	"fmt"
)

// GatewayExternalRouterMAC is the MAC of a router's external port. It must
// differ from GatewayRouterMAC: two ports of one router sharing a MAC makes the
// ARP responder answer for both segments with the same source.
const GatewayExternalRouterMAC = "00:00:00:00:ff:02"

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
	// Chassis pins the router to a gateway chassis. Without it OVN programs the
	// ARP responder for a floating IP and nothing else: no DNAT, no SNAT, and a
	// guest that cannot be reached or reach out.
	Chassis string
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

// EnsureUplink creates the external half of a network's topology: the router's
// external port, the switch port that references it, the localnet port onto the
// provider bridge, the default route out, and the gateway chassis that makes
// NAT work. Every step is idempotent, so this is safe to call on every startup.
func (c *Client) EnsureUplink(ctx context.Context, spec UplinkSpec) error {
	if spec.Network == "" || spec.ProviderBridge == "" || spec.RouterIP == "" || spec.GatewayIP == "" {
		return fmt.Errorf("ovn: uplink needs a network, provider bridge, router address and next hop")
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

	lrpName := ExternalRouterPortName(spec.Network)
	existing, err := c.routerPortByName(ctx, lrpName)
	if err != nil {
		return err
	}
	if existing == nil {
		lrp := &LogicalRouterPort{
			UUID:     namedRef("lrp", lrpName),
			Name:     lrpName,
			Networks: []string{spec.RouterIP},
			MAC:      spec.routerMAC(),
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
	} else if len(existing.Networks) != 1 || existing.Networks[0] != spec.RouterIP || existing.MAC != spec.routerMAC() {
		target := &LogicalRouterPort{
			UUID:     existing.UUID,
			Networks: []string{spec.RouterIP},
			MAC:      spec.routerMAC(),
		}
		ops, err := c.api.Where(existing).Update(target, &target.Networks, &target.MAC)
		if err != nil {
			return err
		}
		if err := c.transact(ctx, ops, "update external router port"); err != nil {
			return err
		}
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

	if err := c.ensureDefaultRoute(ctx, router, spec); err != nil {
		return err
	}
	return c.ensureGatewayChassis(ctx, router, spec.Chassis)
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

// ensureGatewayChassis marks the router as a gateway router. This is the switch
// that makes northd program NAT translation flows; see UplinkSpec.Chassis.
func (c *Client) ensureGatewayChassis(ctx context.Context, router *LogicalRouter, chassis string) error {
	if chassis == "" || router.Options["chassis"] == chassis {
		return nil
	}
	options := map[string]string{}
	for k, v := range router.Options {
		options[k] = v
	}
	options["chassis"] = chassis

	target := &LogicalRouter{UUID: router.UUID, Options: options}
	ops, err := c.api.Where(router).Update(target, &target.Options)
	if err != nil {
		return fmt.Errorf("ovn: cannot set the gateway chassis: %w", err)
	}
	return c.transact(ctx, ops, "set the gateway chassis")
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
