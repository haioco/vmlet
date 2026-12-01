// Package ovn talks to the OVN Northbound database (OVSDB over JSON-RPC) and
// reconciles the desired logical topology derived from vmlet's VM state.
//
// The client uses the pure-Go libovsdb library; when it is not available the
// same operations are expressed as ovn-nbctl commands (see nbctl.go).
package ovn

import (
	"github.com/ovn-org/libovsdb/model"
)

// NorthboundDatabase is the OVSDB database that stores the logical topology.
const NorthboundDatabase = "OVN_Northbound"

// LogicalSwitch is a row of the OVN_Northbound Logical_Switch table. Only the
// columns vmlet needs are modelled; everything else stays untouched.
type LogicalSwitch struct {
	UUID        string            `ovsdb:"_uuid"`
	Name        string            `ovsdb:"name"`
	Ports       []string          `ovsdb:"ports"`
	DNSRecords  []string          `ovsdb:"dns_records"`
	ACLs        []string          `ovsdb:"acls"`
	OtherConfig map[string]string `ovsdb:"other_config"`
	ExternalIDs map[string]string `ovsdb:"external_ids"`
}

// LogicalSwitchPort is a row of the Logical_Switch_Port table.
type LogicalSwitchPort struct {
	UUID          string            `ovsdb:"_uuid"`
	Name          string            `ovsdb:"name"`
	Type          string            `ovsdb:"type"`
	Addresses     []string          `ovsdb:"addresses"`
	Options       map[string]string `ovsdb:"options"`
	PortSecurity  []string          `ovsdb:"port_security"`
	ParentName    *string           `ovsdb:"parent_name"`
	Tag           *int              `ovsdb:"tag"`
	DHCPv4Options *string           `ovsdb:"dhcpv4_options"`
	ExternalIDs   map[string]string `ovsdb:"external_ids"`
}

// LogicalRouter is a row of the Logical_Router table. Note the real schema has
// no other_config on this table; free-form settings live in options.
type LogicalRouter struct {
	UUID         string            `ovsdb:"_uuid"`
	Name         string            `ovsdb:"name"`
	Ports        []string          `ovsdb:"ports"`
	NAT          []string          `ovsdb:"nat"`
	StaticRoutes []string          `ovsdb:"static_routes"`
	Options      map[string]string `ovsdb:"options"`
	ExternalIDs  map[string]string `ovsdb:"external_ids"`
}

// StaticRoute is a row of the Logical_Router_Static_Route table: a prefix and
// the next hop that reaches it. Routes are what make two peered routers
// exchange subnets, rather than only reach each other's link addresses.
type StaticRoute struct {
	UUID        string            `ovsdb:"_uuid"`
	IPPrefix    string            `ovsdb:"ip_prefix"`
	Nexthop     string            `ovsdb:"nexthop"`
	OutputPort  *string           `ovsdb:"output_port"`
	Policy      *string           `ovsdb:"policy"`
	ExternalIDs map[string]string `ovsdb:"external_ids"`
}

// LogicalRouterPort is a row of the Logical_Router_Port table. The real schema
// has no other_config here either; free-form settings live in options.
type LogicalRouterPort struct {
	UUID        string            `ovsdb:"_uuid"`
	Name        string            `ovsdb:"name"`
	Networks    []string          `ovsdb:"networks"`
	MAC         string            `ovsdb:"mac"`
	Peer        *string           `ovsdb:"peer"`
	Options     map[string]string `ovsdb:"options"`
	ExternalIDs map[string]string `ovsdb:"external_ids"`
	// HAChassisGroup is the group that may host this port's gateway. It is the
	// clustered alternative to a router pinned with options:chassis.
	HAChassisGroup *string `ovsdb:"ha_chassis_group"`
}

// HAChassis is one member of an HA_Chassis_Group: a chassis name and the
// priority it runs a gateway at. Higher priority wins.
type HAChassis struct {
	UUID        string            `ovsdb:"_uuid"`
	ChassisName string            `ovsdb:"chassis_name"`
	Priority    int               `ovsdb:"priority"`
	ExternalIDs map[string]string `ovsdb:"external_ids"`
}

// HAChassisGroup is the set of chassis eligible to host a gateway. Referencing
// it from a router port lets OVN move the gateway to another chassis when the
// active one fails, instead of pinning it with options:chassis.
type HAChassisGroup struct {
	UUID        string            `ovsdb:"_uuid"`
	Name        string            `ovsdb:"name"`
	HAChassis   []string          `ovsdb:"ha_chassis"`
	ExternalIDs map[string]string `ovsdb:"external_ids"`
}

// NewClientDBModel builds the libovsdb model of the tables vmlet manages.
func NewClientDBModel() (model.ClientDBModel, error) {
	return model.NewClientDBModel(NorthboundDatabase, map[string]model.Model{
		"Logical_Switch":              &LogicalSwitch{},
		"Logical_Switch_Port":         &LogicalSwitchPort{},
		"Logical_Router":              &LogicalRouter{},
		"Logical_Router_Port":         &LogicalRouterPort{},
		"Logical_Router_Static_Route": &StaticRoute{},
		"DHCP_Options":                &DHCPOptions{},
		"NAT":                         &NAT{},
		"DNS":                         &DNS{},
		"ACL":                         &ACL{},
		"HA_Chassis":                  &HAChassis{},
		"HA_Chassis_Group":            &HAChassisGroup{},
	})
}
