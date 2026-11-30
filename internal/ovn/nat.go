package ovn

import (
	"context"
	"fmt"

	"github.com/ovn-org/libovsdb/client"
	"github.com/ovn-org/libovsdb/model"
	"github.com/ovn-org/libovsdb/ovsdb"
)

// NAT is a row of the Logical_Router.nat target table. OVN's northd turns
// these into dataplane DNAT/SNAT rules.
type NAT struct {
	UUID        string            `ovsdb:"_uuid"`
	ExternalIDs map[string]string `ovsdb:"external_ids"`
	ExternalIP  string            `ovsdb:"external_ip"`
	LogicalIP   string            `ovsdb:"logical_ip"`
	LogicalPort *string           `ovsdb:"logical_port"`
	ExternalMAC *string           `ovsdb:"external_mac"`
	Type        string            `ovsdb:"type"`
}

// NAT types.
const (
	NATTypeDNAT = "dnat"
	NATTypeSNAT = "snat"
	// NATTypeDNATAndSNAT is a floating IP: one row translating in both
	// directions. A dnat-only row only delivers inbound packets — the VM's own
	// replies leave with its private address and die at the next hop, which is
	// why "attach a floating IP" used to change nothing the guest could see.
	NATTypeDNATAndSNAT = "dnat_and_snat"
)

// FloatingIP is one addon entry: a public IPv4 mapped onto a VM's private
// address. This is what the /vms/{id}/ipv4 endpoints add and detach.
type FloatingIP struct {
	// VMID is the vmlet VM the address belongs to. It is recorded in the row's
	// external_ids so list and detach can find a VM's addresses in the
	// database after a restart, when the in-process cache is empty.
	VMID string
	// ExternalIP is the public address being mapped in ("external_ip").
	ExternalIP string
	// InternalIP is the VM's address on its logical network ("logical_ip").
	InternalIP string
	// MAC is the VM's MAC; OVN answers ARP for the external IP with it.
	MAC string
	// Router is the logical router the NAT rule is installed on.
	Router string
	// NetworkID is the network the VM belongs to. It is recorded on the row so
	// the address can be put back on the right router after a restart: the
	// in-process cache that used to supply it is empty by then.
	NetworkID string
}

// natExternalIDs marks a row as vmlet-managed and identifies it by external IP
// plus VM, so attach/detach and pruning can find it again.
func natExternalIDs(vmID, externalIP string) map[string]string {
	return map[string]string{
		"vmlet-managed":  "true",
		"vmlet-vm":       vmID,
		"vmlet-floating": externalIP,
	}
}

// natNetworkExternalIDs is the optional second half of a floating IP's
// identity: which network's router it belongs on.
func natNetworkExternalIDs(networkID string) map[string]string {
	if networkID == "" {
		return nil
	}
	return map[string]string{"vmlet-network-id": networkID}
}

// toNAT renders the floating IP as a dnat_and_snat row, so the VM can both be
// reached on the public address and originate traffic from it.
//
// external_mac is deliberately left unset. It selects OVN's *distributed* NAT,
// which needs logical_port and a chassis-resident port and, on a router with no
// gateway chassis, produces no translation flows at all — northd installs the
// ARP responder and nothing else. On a gateway router (options:chassis) the
// router answers ARP for the public address with its own external port MAC,
// which is the configuration verified live on this host.
func (f FloatingIP) toNAT(vmID string) *NAT {
	ids := natExternalIDs(vmID, f.ExternalIP)
	for k, v := range natNetworkExternalIDs(f.NetworkID) {
		ids[k] = v
	}
	return &NAT{
		ExternalIDs: ids,
		ExternalIP:  f.ExternalIP,
		LogicalIP:   f.InternalIP,
		Type:        NATTypeDNATAndSNAT,
	}
}

// SNATRule is the masquerade entry letting a VM reach the internet without a
// dedicated public IP.
type SNATRule struct {
	// Router hosting the rule.
	Router string
	// LogicalIP is the source address to translate ("" = the network's subnet).
	LogicalIP string
	// ExternalIP is the address presented to the outside world.
	ExternalIP string
}

func (s SNATRule) toNAT() *NAT {
	return &NAT{
		ExternalIDs: natExternalIDs("", s.ExternalIP),
		ExternalIP:  s.ExternalIP,
		LogicalIP:   s.LogicalIP,
		Type:        NATTypeSNAT,
	}
}

// ReconcileNAT drives the logical router's NAT rows to the desired floating-IP
// and SNAT sets in one transaction, returning the number of rows created and
// deleted. Idempotent: re-applying the same state is a no-op.
func (c *Client) ReconcileNAT(ctx context.Context, floating []FloatingIP, snats []SNATRule) (*NATResult, error) {
	routers, err := c.ListRouters(ctx)
	if err != nil {
		return nil, err
	}
	current, err := c.ListNATs(ctx)
	if err != nil {
		return nil, err
	}

	routerByName := make(map[string]*LogicalRouter, len(routers))
	for i := range routers {
		routerByName[routers[i].Name] = &routers[i]
	}
	currentByKey := indexNATs(current)

	result := &NATResult{}
	var ops []ovsdb.Operation

	for _, f := range floating {
		if f.ExternalIP == "" || f.InternalIP == "" {
			continue
		}
		router, ok := routerByName[f.Router]
		if !ok {
			return nil, fmt.Errorf("ovn: logical router %q does not exist", f.Router)
		}

		key := natKey(NATTypeDNATAndSNAT, f.ExternalIP, f.InternalIP, "")
		if _, exists := currentByKey[key]; !exists {
			row := f.toNAT(vmIDFor(f))
			named := namedRef("nat", key)
			row.UUID = named
			createOps, err := c.api.Create(row)
			if err != nil {
				return nil, fmt.Errorf("ovn: cannot build create op for NAT %s: %w", f.ExternalIP, err)
			}
			ops = append(ops, createOps...)
			// The router's nat column must reference the new row in the same
			// transaction, so a later read sees the rule already attached.
			refOps, err := mutateRouterRef(c.api, router.UUID, ovsdb.MutateOperationInsert, named)
			if err != nil {
				return nil, err
			}
			ops = append(ops, refOps...)
			result.Created++
			continue
		}

		// Nothing about an existing floating IP can drift: the row is fully
		// described by its key, so an existing entry is already correct.
		continue
	}

	for _, s := range snats {
		if s.ExternalIP == "" {
			continue
		}
		router, ok := routerByName[s.Router]
		if !ok {
			return nil, fmt.Errorf("ovn: logical router %q does not exist", s.Router)
		}

		key := natKey(NATTypeSNAT, s.ExternalIP, s.LogicalIP, "")
		if _, exists := currentByKey[key]; exists {
			continue
		}
		row := s.toNAT()
		named := namedRef("nat", key)
		row.UUID = named
		createOps, err := c.api.Create(row)
		if err != nil {
			return nil, fmt.Errorf("ovn: cannot build create op for SNAT %s: %w", s.ExternalIP, err)
		}
		ops = append(ops, createOps...)
		refOps, err := mutateRouterRef(c.api, router.UUID, ovsdb.MutateOperationInsert, named)
		if err != nil {
			return nil, err
		}
		ops = append(ops, refOps...)
		result.Created++
	}

	// Rows no longer desired: detach from the router, then delete.
	desired := map[string]bool{}
	for _, f := range floating {
		desired[natKey(NATTypeDNATAndSNAT, f.ExternalIP, f.InternalIP, "")] = true
	}
	for _, s := range snats {
		desired[natKey(NATTypeSNAT, s.ExternalIP, s.LogicalIP, "")] = true
	}

	for i := range current {
		row := current[i]
		if row.ExternalIDs["vmlet-managed"] != "true" {
			continue
		}
		key := natKey(row.Type, row.ExternalIP, row.LogicalIP, "")
		if desired[key] {
			continue
		}
		for _, router := range routers {
			if containsString(router.NAT, row.UUID) {
				deleteOps, err := mutateRouterRef(c.api, router.UUID, ovsdb.MutateOperationDelete, row.UUID)
				if err != nil {
					return nil, err
				}
				ops = append(ops, deleteOps...)
			}
		}
		deleteOps, err := c.api.Where(&row).Delete()
		if err != nil {
			return nil, fmt.Errorf("ovn: cannot build delete op for NAT %s: %w", row.UUID, err)
		}
		ops = append(ops, deleteOps...)
		result.Deleted++
	}

	if err := c.transact(ctx, ops, "reconcile OVN NAT"); err != nil {
		return nil, err
	}
	return result, nil
}

// NATResult reports what a reconcile changed, so idempotency is assertable.
type NATResult struct {
	Created int
	Updated int
	Deleted int
}

// ListNATs returns the NAT rows currently in the database.
func (c *Client) ListNATs(ctx context.Context) ([]NAT, error) {
	rows := []NAT{}
	if err := c.api.List(ctx, &rows); err != nil {
		return nil, fmt.Errorf("ovn: listing NAT rows: %w", err)
	}
	return rows, nil
}

// natKey identifies a row by the tuple that makes it unique.
func natKey(natType, externalIP, logicalIP, logicalPort string) string {
	return fmt.Sprintf("%s|%s|%s|%s", natType, externalIP, logicalIP, logicalPort)
}

func indexNATs(rows []NAT) map[string]*NAT {
	out := make(map[string]*NAT, len(rows))
	for i := range rows {
		row := rows[i]
		out[natKey(row.Type, row.ExternalIP, row.LogicalIP, strPtrValue(row.LogicalPort))] = &row
	}
	return out
}

// vmIDFor derives the VM tag for a floating IP from the router it hangs off,
// until the caller passes the VM id explicitly.
func vmIDFor(f FloatingIP) string {
	return f.VMID
}

// mutateRouterRef inserts or deletes a NAT row reference in a router's nat set.
// The pattern matches mutatePortReference: a single mutating operation on the
// router, bound by a _uuid condition.
func mutateRouterRef(api client.API, routerUUID string, mutator ovsdb.Mutator, natUUID string) ([]ovsdb.Operation, error) {
	target := &LogicalRouter{}
	ops, err := api.WhereAll(target, model.Condition{
		Field:    &target.UUID,
		Function: ovsdb.ConditionEqual,
		Value:    routerUUID,
	}).Mutate(target, model.Mutation{
		Field:   &target.NAT,
		Mutator: mutator,
		Value:   []string{natUUID},
	})
	if err != nil {
		return nil, fmt.Errorf("ovn: cannot build router nat reference op: %w", err)
	}
	return ops, nil
}

// PortForwardSpec describes a port-level DNAT rule.
type PortForwardSpec struct {
	ExternalIP   string
	ExternalPort int
	InternalIP   string
	InternalPort int
	Protocol     string // "tcp" or "udp"
	MAC          string // VM MAC for ARP
	Router       string
	VMID         string
}

// EnsurePortForward creates a DNAT row mapping externalIP:externalPort to
// internalIP:internalPort on the given router. Idempotent.
func (c *Client) EnsurePortForward(ctx context.Context, spec PortForwardSpec) error {
	if spec.ExternalIP == "" || spec.InternalIP == "" || spec.ExternalPort == 0 || spec.InternalPort == 0 {
		return fmt.Errorf("ovn: port forward requires external/internal IP and both ports")
	}
	router, ok := c.routerByName(ctx, spec.Router)
	if !ok {
		return fmt.Errorf("ovn: logical router %q does not exist", spec.Router)
	}

	extIP := fmt.Sprintf("%s:%d", spec.ExternalIP, spec.ExternalPort)
	intIP := fmt.Sprintf("%s:%d", spec.InternalIP, spec.InternalPort)

	// Check if already exists
	nats, err := c.ListNATs(ctx)
	if err != nil {
		return err
	}
	for _, n := range nats {
		if n.ExternalIDs["vmlet-vm"] == spec.VMID &&
			n.ExternalIP == extIP && n.LogicalIP == intIP {
			return nil
		}
	}

	row := &NAT{
		ExternalIDs: map[string]string{
			"vmlet-managed": "true",
			"vmlet-vm":      spec.VMID,
			"vmlet-portfwd": fmt.Sprintf("%d->%d", spec.ExternalPort, spec.InternalPort),
		},
		ExternalIP: extIP,
		LogicalIP:  intIP,
		Type:       NATTypeDNAT,
	}
	if spec.MAC != "" {
		mac := spec.MAC
		row.ExternalMAC = &mac
	}

	named := namedRef("nat", fmt.Sprintf("pf-%s-%d", spec.VMID, spec.ExternalPort))
	row.UUID = named
	createOps, err := c.api.Create(row)
	if err != nil {
		return fmt.Errorf("ovn: cannot build create op for port forward: %w", err)
	}
	ops := append([]ovsdb.Operation{}, createOps...)
	refOps, err := mutateRouterRef(c.api, router.UUID, ovsdb.MutateOperationInsert, named)
	if err != nil {
		return err
	}
	ops = append(ops, refOps...)
	return c.transact(ctx, ops, "create port forward")
}

// DropPortForward removes a port forward rule.
func (c *Client) DropPortForward(ctx context.Context, vmID, externalIP string, externalPort int) error {
	nats, err := c.ListNATs(ctx)
	if err != nil {
		return err
	}
	routers, _ := c.ListRouters(ctx)

	var ops []ovsdb.Operation
	for i := range nats {
		n := nats[i]
		if n.ExternalIDs["vmlet-vm"] != vmID {
			continue
		}
		if n.ExternalIDs["vmlet-portfwd"] == "" {
			continue
		}
		extIP := fmt.Sprintf("%s:%d", externalIP, externalPort)
		if n.ExternalIP != extIP {
			continue
		}
		for _, r := range routers {
			if containsString(r.NAT, n.UUID) {
				delOps, err := mutateRouterRef(c.api, r.UUID, ovsdb.MutateOperationDelete, n.UUID)
				if err != nil {
					return err
				}
				ops = append(ops, delOps...)
			}
		}
		delOps, err := c.api.Where(&n).Delete()
		if err != nil {
			return err
		}
		ops = append(ops, delOps...)
	}
	if len(ops) == 0 {
		return nil
	}
	return c.transact(ctx, ops, "drop port forward")
}

// routerByName looks up a router by name.
func (c *Client) routerByName(ctx context.Context, name string) (LogicalRouter, bool) {
	routers, err := c.ListRouters(ctx)
	if err != nil {
		return LogicalRouter{}, false
	}
	for _, r := range routers {
		if r.Name == name {
			return r, true
		}
	}
	return LogicalRouter{}, false
}
