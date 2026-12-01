package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/mux"

	"github.com/haioco/vmlet/internal/models"
	"github.com/haioco/vmlet/internal/storage"
)

// createSubnetHandler: POST /networks/{id}/subnets
//
// A subnet is an additional L2 segment on the VPC's existing router, so VMs on
// different subnets route to each other with no extra hop. The primary subnet
// is the network row itself and is not represented here.
func (s *HTTPServer) createSubnetHandler(w http.ResponseWriter, r *http.Request) {
	networkID := mux.Vars(r)["id"]
	if s.vmStateStorage == nil {
		http.Error(w, "storage unavailable", http.StatusInternalServerError)
		return
	}
	parent, err := s.vmStateStorage.LoadNetwork(networkID)
	if err != nil || parent == nil {
		http.Error(w, "network not found", http.StatusNotFound)
		return
	}

	var req struct {
		ID         string   `json:"id"`
		Name       string   `json:"name"`
		CIDR       string   `json:"cidr"`
		Gateway    string   `json:"gateway"`
		DNSServers []string `json:"dns_servers"`
		CreatedAt  string   `json:"created_at,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid request body: %v", err), http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		http.Error(w, "name is required", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.CIDR) == "" {
		http.Error(w, "cidr is required", http.StatusBadRequest)
		return
	}

	sub := &models.Subnet{
		ID:         req.ID,
		NetworkID:  networkID,
		Name:       strings.TrimSpace(req.Name),
		CIDR:       strings.TrimSpace(req.CIDR),
		Gateway:    strings.TrimSpace(req.Gateway),
		DNSServers: req.DNSServers,
		CreatedAt:  time.Now(),
	}
	if sub.ID == "" {
		sub.ID = uuid.New().String()
	}
	if req.CreatedAt != "" {
		if t, err := time.Parse(time.RFC3339Nano, req.CreatedAt); err == nil {
			sub.CreatedAt = t
		}
	}
	if err := s.validateSubnet(parent, sub); err != nil {
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}

	if err := s.vmStateStorage.SaveSubnet(sub); err != nil {
		http.Error(w, fmt.Sprintf("failed to save subnet: %v", err), http.StatusInternalServerError)
		return
	}
	s.refreshOVNNetworks()

	// A forwarded create is a replica and must not replicate onwards.
	if r.Header.Get(forwardedHeader) == "" {
		s.replicateSubnetToPeers(parent, sub)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(sub)
}

// validateSubnet checks a candidate subnet against the VPC, its siblings and
// every other VPC: overlapping CIDRs on one shared router/NB would make address
// allocation and routing ambiguous.
func (s *HTTPServer) validateSubnet(parent *models.Network, sub *models.Subnet) error {
	ip, ipNet, err := net.ParseCIDR(sub.CIDR)
	if err != nil || ip.To4() == nil {
		return fmt.Errorf("invalid IPv4 cidr %q", sub.CIDR)
	}
	ones, bits := ipNet.Mask.Size()
	if bits != 32 || ones > 30 {
		return fmt.Errorf("subnet %q must have at least two usable addresses", sub.CIDR)
	}

	if sub.Gateway == "" {
		sub.Gateway = firstUsableIP(ipNet)
	}
	gw := net.ParseIP(sub.Gateway)
	if gw == nil || gw.To4() == nil {
		return fmt.Errorf("invalid gateway %q", sub.Gateway)
	}
	if !ipNet.Contains(gw) || gw.Equal(ipNet.IP) || gw.Equal(broadcastIP(ipNet)) {
		return fmt.Errorf("gateway %s is not a usable address in %s", sub.Gateway, sub.CIDR)
	}

	nets, err := s.vmStateStorage.LoadAllNetworksWithSubnets()
	if err != nil {
		return fmt.Errorf("failed to load networks: %w", err)
	}
	for _, n := range nets {
		for _, existing := range n.Subnets {
			if existing.ID == sub.ID {
				continue
			}
			if n.ID == parent.ID && existing.Name == sub.Name {
				return fmt.Errorf("subnet name %q already exists in %s", sub.Name, parent.Name)
			}
			if cidrOverlaps(sub.CIDR, existing.CIDR) {
				return fmt.Errorf("subnet %s overlaps %s (%s) in %s", sub.CIDR, existing.Name, existing.CIDR, n.Name)
			}
		}
		if n.ID == parent.ID {
			// The primary subnet has no row of its own.
			if cidrOverlaps(sub.CIDR, n.CIDR) {
				return fmt.Errorf("subnet %s overlaps the primary subnet %s of %s", sub.CIDR, n.CIDR, n.Name)
			}
			continue
		}
		if cidrOverlaps(sub.CIDR, n.CIDR) {
			return fmt.Errorf("subnet %s overlaps %s (%s)", sub.CIDR, n.Name, n.CIDR)
		}
	}
	return nil
}

func cidrOverlaps(a, b string) bool {
	_, an, err := net.ParseCIDR(a)
	if err != nil {
		return false
	}
	_, bn, err := net.ParseCIDR(b)
	if err != nil {
		return false
	}
	return an.Contains(bn.IP) || bn.Contains(an.IP)
}

func firstUsableIP(n *net.IPNet) string {
	ip := make(net.IP, len(n.IP))
	copy(ip, n.IP)
	ip[len(ip)-1] |= 1
	return ip.String()
}

func broadcastIP(n *net.IPNet) net.IP {
	ip := make(net.IP, len(n.IP))
	for i := range ip {
		ip[i] = n.IP[i] | ^n.Mask[i]
	}
	return ip
}

// refreshOVNNetworks re-reads every VPC with its subnets and hands the complete
// set to the OVN backend, which reconciles the new segment immediately.
func (s *HTTPServer) refreshOVNNetworks() {
	b := s.manager.GetOVNBackend()
	if b == nil || s.vmStateStorage == nil {
		return
	}
	nets, err := s.vmStateStorage.LoadAllNetworksWithSubnets()
	if err != nil {
		return
	}
	_ = b.SetNetworks(toOVNNetworks(nets))
}

// listSubnetsHandler: GET /networks/{id}/subnets
func (s *HTTPServer) listSubnetsHandler(w http.ResponseWriter, r *http.Request) {
	networkID := mux.Vars(r)["id"]
	if s.vmStateStorage == nil {
		http.Error(w, "storage unavailable", http.StatusInternalServerError)
		return
	}
	subnets, err := s.vmStateStorage.LoadSubnets(networkID)
	if err != nil {
		http.Error(w, fmt.Sprintf("failed to load subnets: %v", err), http.StatusInternalServerError)
		return
	}
	if subnets == nil {
		subnets = []models.Subnet{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(subnets)
}

// getSubnetHandler: GET /networks/{id}/subnets/{subnet_id}
func (s *HTTPServer) getSubnetHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	if s.vmStateStorage == nil {
		http.Error(w, "storage unavailable", http.StatusInternalServerError)
		return
	}
	subnet, err := s.vmStateStorage.LoadSubnet(vars["subnet_id"])
	if err != nil || subnet == nil || subnet.NetworkID != vars["id"] {
		http.Error(w, "subnet not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(subnet)
}

// deleteSubnetHandler: DELETE /networks/{id}/subnets/{subnet_id}
func (s *HTTPServer) deleteSubnetHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	if s.vmStateStorage == nil {
		http.Error(w, "storage unavailable", http.StatusInternalServerError)
		return
	}
	subnet, err := s.vmStateStorage.LoadSubnet(vars["subnet_id"])
	if err != nil || subnet == nil || subnet.NetworkID != vars["id"] {
		http.Error(w, "subnet not found", http.StatusNotFound)
		return
	}

	// Deleting a segment with VMs on it would strand them: they keep an
	// address in a range the router no longer serves.
	if vms, err := s.vmStateStorage.LoadAllVMs(); err == nil {
		for _, vm := range vms {
			if vm.Network.SubnetID == subnet.ID {
				http.Error(w, fmt.Sprintf("subnet still has VM %s attached", vm.ID), http.StatusConflict)
				return
			}
		}
	}

	if err := s.vmStateStorage.DeleteSubnet(subnet.ID); err != nil {
		http.Error(w, fmt.Sprintf("failed to delete subnet: %v", err), http.StatusInternalServerError)
		return
	}
	s.refreshOVNNetworks()
	if r.Header.Get(forwardedHeader) == "" {
		s.replicateSubnetDeleteToPeers(vars["id"], subnet.ID)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"message": "subnet deleted", "id": subnet.ID})
}

// replicateSubnetToPeers pushes a subnet to every registered peer, mirroring
// how VPCs themselves are replicated. Best-effort: a down peer catches up when
// it next registers.
func (s *HTTPServer) replicateSubnetToPeers(parent *models.Network, sub *models.Subnet) {
	if s.vmStateStorage == nil {
		return
	}
	peers, err := s.vmStateStorage.ListNodes()
	if err != nil {
		return
	}
	for _, n := range peers {
		if n.ID == s.selfNodeID() {
			continue
		}
		if err := s.pushSubnetToNode(n, parent.ID, sub); err != nil {
			fmt.Printf("nodes: cannot replicate subnet %s to %s: %v\n", sub.Name, n.ID, err)
		}
	}
}

func (s *HTTPServer) replicateSubnetDeleteToPeers(networkID, subnetID string) {
	if s.vmStateStorage == nil {
		return
	}
	peers, err := s.vmStateStorage.ListNodes()
	if err != nil {
		return
	}
	for _, n := range peers {
		if n.ID == s.selfNodeID() {
			continue
		}
		if err := s.deleteSubnetOnNode(n, networkID, subnetID); err != nil {
			fmt.Printf("nodes: cannot delete subnet %s on %s: %v\n", subnetID, n.ID, err)
		}
	}
}

func (s *HTTPServer) pushSubnetToNode(node *storage.NodeRecord, networkID string, sub *models.Subnet) error {
	body, err := json.Marshal(map[string]interface{}{
		"id":          sub.ID,
		"name":        sub.Name,
		"cidr":        sub.CIDR,
		"gateway":     sub.Gateway,
		"dns_servers": sub.DNSServers,
		"created_at":  sub.CreatedAt.Format(time.RFC3339Nano),
	})
	if err != nil {
		return err
	}
	return s.subnetPeerRequest(node, http.MethodPost,
		node.Endpoint+"/networks/"+networkID+"/subnets", body,
		http.StatusCreated, http.StatusOK)
}

func (s *HTTPServer) deleteSubnetOnNode(node *storage.NodeRecord, networkID, subnetID string) error {
	return s.subnetPeerRequest(node, http.MethodDelete,
		node.Endpoint+"/networks/"+networkID+"/subnets/"+subnetID, nil,
		http.StatusOK, http.StatusNotFound)
}

func (s *HTTPServer) subnetPeerRequest(node *storage.NodeRecord, method, url string, body []byte, ok ...int) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set(forwardedHeader, "1")
	if node.Token != "" {
		req.Header.Set("X-Migration-Token", node.Token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	for _, code := range ok {
		if resp.StatusCode == code {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
			return nil
		}
	}
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
}
