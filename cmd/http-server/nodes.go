// nodes.go — multi-node cluster support.
//
// A vmlet cluster is one shared OVN Northbound/Southbound control plane with N
// data-plane nodes, each running its own vmlet. Every node knows its own
// identity (MICROVM_NODE_ID), and one of them acts as the front door: it keeps
// a registry of peers, heartbeats them, places new VMs on the best node, and
// proxies a VM's API requests to the node that owns it.
//
// The OVN overlay does the actual cross-node plumbing — a VPC is a logical
// switch in the shared NB, so two VMs on different nodes share L2. This file
// only implements the control plane: registry, heartbeat, placement, proxying.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"github.com/haioco/vmlet/internal/migration"
	"github.com/haioco/vmlet/internal/models"
	"github.com/haioco/vmlet/internal/network"
	"github.com/haioco/vmlet/internal/storage"
)

const (
	// forwardedHeader marks a request that already came through another
	// node's proxy. A node that sees it serves locally and never proxies
	// again, which is what stops two front doors looping a request forever.
	forwardedHeader = "X-Vmlet-Forwarded"

	// nodeStaleAfter is how long a node stays "online" without a heartbeat.
	// It is three heartbeat intervals, so one lost probe is not an outage.
	nodeStaleAfter = 45 * time.Second
)

// nodeInfoResponse is what a node reports about itself (GET /node/info) and
// what the front door stores per peer. It deliberately carries no token.
type nodeInfoResponse struct {
	NodeID         string    `json:"node_id"`
	Endpoint       string    `json:"endpoint"`
	Chassis        string    `json:"chassis,omitempty"`
	VCPUsTotal     int       `json:"vcpus_total"`
	VCPUsUsed      int       `json:"vcpus_used"`
	MemoryMBTotal  int64     `json:"memory_mb_total"`
	MemoryMBUsed   int64     `json:"memory_mb_used"`
	StorageMBTotal int64     `json:"storage_mb_total"`
	StorageMBUsed  int64     `json:"storage_mb_used"`
	Online         bool      `json:"online"`
	LastSeen       time.Time `json:"last_seen,omitempty"`
}

// ownsVM reports whether this process runs the VM.
//
// Records written before nodes had identities say "local-node" (the old
// hardcoded default) or nothing at all. Treating those as remote would make
// the front door proxy its own VMs to a node that does not exist and stop
// auto-starting them, which is exactly what happened the first time a node id
// was configured on an existing install. "local-node" only means remote when
// a peer genuinely registered under that id.
func (s *HTTPServer) ownsVM(vm *models.MicroVMInstance) bool {
	if vm.NodeID == "" || vm.NodeID == s.selfNodeID() {
		return true
	}
	return vm.NodeID == "local-node" && s.nodeByID("local-node") == nil
}

// selfNodeID is this process's identity. MICROVM_NODE_ID wins because it is
// stable and operator-chosen; MICROVM_NODE_DOMAIN (the migration node name)
// is the fallback so a host already configured for migration keeps its name.
func (s *HTTPServer) selfNodeID() string {
	if v := strings.TrimSpace(os.Getenv("MICROVM_NODE_ID")); v != "" {
		return v
	}
	if strings.TrimSpace(s.nodeDomain) != "" {
		return s.nodeDomain
	}
	return "local-node"
}

// selfEndpoint is where peers can reach this node. Operators on a multi-NIC
// host set MICROVM_NODE_ENDPOINT explicitly; the default is loopback, which is
// correct for a single-host cluster and useless (but harmless) elsewhere.
func (s *HTTPServer) selfEndpoint() string {
	if v := strings.TrimSpace(os.Getenv("MICROVM_NODE_ENDPOINT")); v != "" {
		return strings.TrimRight(v, "/")
	}
	host := "127.0.0.1"
	if strings.TrimSpace(s.nodeDomain) != "" {
		host = s.nodeDomain
	}
	port := s.listenPort
	if port == 0 {
		port = 8080
	}
	return fmt.Sprintf("http://%s:%d", host, port)
}

// localNodeInfo builds this node's self-report. "Used" is the sum of the
// resources of the VMs this process owns, so placement accounts for load it
// has already accepted. Storage total is the free space on the storage pool
// rather than its raw size: that is the number placement must not overspend.
func (s *HTTPServer) localNodeInfo() nodeInfoResponse {
	info := nodeInfoResponse{
		NodeID:   s.selfNodeID(),
		Endpoint: s.selfEndpoint(),
		Chassis:  network.LocalChassisName(),
		Online:   true,
		LastSeen: time.Now(),
	}
	if gathered, err := migration.GatherNodeInfo(s.selfNodeID()); err == nil {
		info.VCPUsTotal = gathered.NumVCPUs
		info.MemoryMBTotal = gathered.TotalMemMB
		info.StorageMBTotal = gathered.ZFSAvailBytes / (1024 * 1024)
	} else {
		log.Printf("node info: cannot gather host capacity: %v", err)
	}

	for _, vm := range s.snapshotVMMap() {
		// A shadow record for a remote VM must not count against this node.
		if !s.ownsVM(vm) {
			continue
		}
		if vm.Status != models.MicroVMStatusRunning && vm.Status != models.MicroVMStatusCreating {
			continue
		}
		info.VCPUsUsed += int(vm.Resources.VCPUs)
		info.MemoryMBUsed += int64(vm.Resources.MemoryMB)
		info.StorageMBUsed += int64(vm.Resources.StorageMB)
	}
	return info
}

// nodeInfoHandler answers a peer's heartbeat probe with this node's capacity.
func (s *HTTPServer) nodeInfoHandler(w http.ResponseWriter, r *http.Request) {
	if !s.authorizePeer(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.localNodeInfo())
}

// authorizePeer enforces the shared node-to-node secret, but only when one is
// configured: an unconfigured single host has nobody to authenticate, and
// failing closed there would disable the whole cluster API on a laptop.
func (s *HTTPServer) authorizePeer(r *http.Request) bool {
	token := migrationToken()
	if token == "" {
		return true
	}
	if r.Header.Get(forwardedHeader) != "" {
		// Already authenticated by the front door that forwarded this.
		return true
	}
	return r.Header.Get("X-Migration-Token") == token
}

// listNodesHandler returns the registry: this node first, then every peer.
func (s *HTTPServer) listNodesHandler(w http.ResponseWriter, r *http.Request) {
	out := []nodeInfoResponse{s.localNodeInfo()}

	if s.vmStateStorage != nil {
		nodes, err := s.vmStateStorage.ListNodes()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for _, n := range nodes {
			if n.ID == s.selfNodeID() {
				continue
			}
			out = append(out, nodeInfoResponse{
				NodeID:         n.ID,
				Endpoint:       n.Endpoint,
				Chassis:        n.Chassis,
				VCPUsTotal:     n.VCPUsTotal,
				VCPUsUsed:      n.VCPUsUsed,
				MemoryMBTotal:  n.MemoryMBTotal,
				MemoryMBUsed:   n.MemoryMBUsed,
				StorageMBTotal: n.StorageMBTotal,
				StorageMBUsed:  n.StorageMBUsed,
				Online:         time.Since(n.LastSeen) < nodeStaleAfter,
				LastSeen:       n.LastSeen,
			})
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// registerNodeRequest is the body of POST /nodes.
type registerNodeRequest struct {
	ID       string `json:"id"`
	Endpoint string `json:"endpoint"`
	Token    string `json:"token,omitempty"`
}

// registerNodeHandler adds (or updates) a peer. The token defaults to the
// shared migration secret so an operator does not have to repeat it.
func (s *HTTPServer) registerNodeHandler(w http.ResponseWriter, r *http.Request) {
	var req registerNodeRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON body; expected {\"id\":\"node-b\",\"endpoint\":\"http://10.0.0.2:8081\"}", http.StatusBadRequest)
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	req.Endpoint = strings.TrimRight(strings.TrimSpace(req.Endpoint), "/")
	if req.ID == "" || req.Endpoint == "" {
		http.Error(w, "a node needs both an id and an endpoint", http.StatusBadRequest)
		return
	}
	if req.ID == s.selfNodeID() {
		http.Error(w, "that id is this node; it registers itself", http.StatusBadRequest)
		return
	}
	if _, err := url.ParseRequestURI(req.Endpoint); err != nil {
		http.Error(w, fmt.Sprintf("invalid endpoint: %v", err), http.StatusBadRequest)
		return
	}
	if s.vmStateStorage == nil {
		http.Error(w, "node registry needs SQLite storage", http.StatusServiceUnavailable)
		return
	}
	token := req.Token
	if token == "" {
		token = migrationToken()
	}
	n := &storage.NodeRecord{
		ID:       req.ID,
		Endpoint: req.Endpoint,
		Token:    token,
		LastSeen: time.Now(),
	}
	if err := s.vmStateStorage.UpsertNode(n); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Probe immediately so the operator sees a real online flag (and a typo'd
	// endpoint is reported now, not on the first heartbeat).
	s.refreshOneNode(n.ID)
	// A node joining an existing cluster needs the VPCs that already exist,
	// not just the ones created after it arrived.
	s.syncNetworksToNode(n)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"id":       req.ID,
		"endpoint": req.Endpoint,
		"message":  "node registered",
	})
}

// deleteNodeHandler drops a peer from the registry. It does not touch the
// peer's VMs; they simply stop being reachable through this front door.
func (s *HTTPServer) deleteNodeHandler(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	if id == s.selfNodeID() {
		http.Error(w, "cannot delete this node from itself", http.StatusBadRequest)
		return
	}
	if s.vmStateStorage == nil {
		http.Error(w, "node registry needs SQLite storage", http.StatusServiceUnavailable)
		return
	}
	if err := s.vmStateStorage.DeleteNode(id); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"id": id, "message": "node removed"})
}

// seedNodesFromEnv registers the peers named in MICROVM_PEER_NODES
// ("node-b=http://10.0.0.2:8081,node-c=http://10.0.0.3:8081"). Static config
// beats an API call for the bootstrapping case, and re-seeding is an upsert,
// so it is safe on every restart.
func (s *HTTPServer) seedNodesFromEnv() {
	if s.vmStateStorage == nil {
		return
	}
	raw := strings.TrimSpace(os.Getenv("MICROVM_PEER_NODES"))
	if raw == "" {
		return
	}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		kv := strings.SplitN(part, "=", 2)
		if len(kv) != 2 {
			log.Printf("nodes: ignoring malformed MICROVM_PEER_NODES entry %q (want id=endpoint)", part)
			continue
		}
		id := strings.TrimSpace(kv[0])
		endpoint := strings.TrimRight(strings.TrimSpace(kv[1]), "/")
		if id == "" || endpoint == "" || id == s.selfNodeID() {
			continue
		}
		n := &storage.NodeRecord{ID: id, Endpoint: endpoint, Token: migrationToken(), LastSeen: time.Now()}
		if err := s.vmStateStorage.UpsertNode(n); err != nil {
			log.Printf("nodes: cannot seed %s: %v", id, err)
			continue
		}
		log.Printf("🖥️  registered peer node %s at %s", id, endpoint)
		s.syncNetworksToNode(n)
	}
}

// nodeHeartbeatLoop refreshes every registered peer on an interval. It never
// deletes a peer that stops answering: the node stays registered and simply
// goes offline, so it comes back when the process does.
func (s *HTTPServer) nodeHeartbeatLoop() {
	interval := 15 * time.Second
	if v := os.Getenv("MICROVM_NODE_HEARTBEAT_SEC"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			interval = time.Duration(n) * time.Second
		}
	}
	for {
		s.refreshPeerNodes()
		time.Sleep(interval)
	}
}

func (s *HTTPServer) refreshPeerNodes() {
	if s.vmStateStorage == nil {
		return
	}
	nodes, err := s.vmStateStorage.ListNodes()
	if err != nil {
		log.Printf("nodes: cannot list peers: %v", err)
		return
	}
	for _, n := range nodes {
		if n.ID == s.selfNodeID() {
			continue
		}
		s.refreshOneNode(n.ID)
	}
}

// refreshOneNode probes one peer and updates its capacity and last-seen.
func (s *HTTPServer) refreshOneNode(id string) {
	n, err := s.vmStateStorage.GetNode(id)
	if err != nil || n == nil {
		return
	}
	info, err := s.fetchNodeInfo(n)
	if err != nil {
		// Leave last_seen alone: that is exactly what makes the peer read as
		// offline once the staleness window passes.
		log.Printf("nodes: heartbeat to %s (%s) failed: %v", n.ID, n.Endpoint, err)
		return
	}
	n.Chassis = info.Chassis
	n.LastSeen = time.Now()
	n.VCPUsTotal = info.VCPUsTotal
	n.VCPUsUsed = info.VCPUsUsed
	n.MemoryMBTotal = info.MemoryMBTotal
	n.MemoryMBUsed = info.MemoryMBUsed
	n.StorageMBTotal = info.StorageMBTotal
	n.StorageMBUsed = info.StorageMBUsed
	if err := s.vmStateStorage.RefreshNode(n); err != nil {
		log.Printf("nodes: cannot store heartbeat for %s: %v", id, err)
	}
}

func (s *HTTPServer) fetchNodeInfo(n *storage.NodeRecord) (*nodeInfoResponse, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.Endpoint+"/node/info", nil)
	if err != nil {
		return nil, err
	}
	if n.Token != "" {
		req.Header.Set("X-Migration-Token", n.Token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var info nodeInfoResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&info); err != nil {
		return nil, err
	}
	return &info, nil
}

// nodeHasCapacity reports whether a node can take one more VM. A zero total
// means "unknown", and an unknown limit is not a reason to reject — otherwise
// a node whose capacity probe failed once could never receive a VM again.
func nodeHasCapacity(n *storage.NodeRecord, vcpus, memoryMB, storageMB uint32) bool {
	if n.MemoryMBTotal > 0 && n.MemoryMBTotal-n.MemoryMBUsed < int64(memoryMB)+1024 {
		return false
	}
	if n.StorageMBTotal > 0 && n.StorageMBTotal-n.StorageMBUsed < int64(storageMB) {
		return false
	}
	if n.VCPUsTotal > 0 && n.VCPUsTotal-n.VCPUsUsed < int(vcpus) {
		return false
	}
	return true
}

// choosePlacementNode decides where a new VM goes. A nil record means "this
// node", which keeps the single-node path completely unchanged. With no
// explicit node_id the least-allocated node wins, so a cluster fills evenly.
func (s *HTTPServer) choosePlacementNode(nodeID string, vcpus, memoryMB, storageMB uint32) (*storage.NodeRecord, error) {
	return s.choosePlacementFor(nodeID, "", vcpus, memoryMB, storageMB)
}

// choosePlacementFor is choosePlacementNode with an optional spread group. When
// a group is set, the node already hosting the fewest members wins before
// utilisation is considered; utilisation is the tie-breaker, so a group of N
// lands on N nodes instead of piling onto the emptiest one.
func (s *HTTPServer) choosePlacementFor(nodeID, spreadGroup string, vcpus, memoryMB, storageMB uint32) (*storage.NodeRecord, error) {
	self := s.selfNodeID()

	if nodeID != "" {
		if nodeID == self {
			return nil, nil
		}
		if s.vmStateStorage == nil {
			return nil, fmt.Errorf("cannot place on %q: this node has no registry", nodeID)
		}
		n, err := s.vmStateStorage.GetNode(nodeID)
		if err != nil {
			return nil, err
		}
		if n == nil {
			return nil, fmt.Errorf("unknown node %q (POST /nodes to register it)", nodeID)
		}
		if time.Since(n.LastSeen) >= nodeStaleAfter {
			return nil, fmt.Errorf("node %q is offline (last heartbeat %s)", nodeID, n.LastSeen.Format(time.RFC3339))
		}
		return n, nil
	}

	// Automatic placement. This node is always a candidate, so a cluster of
	// one behaves exactly like the standalone server it was.
	selfInfo := s.localNodeInfo()
	selfRec := &storage.NodeRecord{
		ID: self, VCPUsTotal: selfInfo.VCPUsTotal, VCPUsUsed: selfInfo.VCPUsUsed,
		MemoryMBTotal: selfInfo.MemoryMBTotal, MemoryMBUsed: selfInfo.MemoryMBUsed,
		StorageMBTotal: selfInfo.StorageMBTotal, StorageMBUsed: selfInfo.StorageMBUsed,
	}
	candidates := []*storage.NodeRecord{}
	if nodeHasCapacity(selfRec, vcpus, memoryMB, storageMB) {
		candidates = append(candidates, selfRec)
	}

	if s.vmStateStorage != nil {
		peers, err := s.vmStateStorage.ListNodes()
		if err == nil {
			for _, p := range peers {
				if p.ID == self || time.Since(p.LastSeen) >= nodeStaleAfter {
					continue
				}
				if nodeHasCapacity(p, vcpus, memoryMB, storageMB) {
					candidates = append(candidates, p)
				}
			}
		}
	}

	if len(candidates) == 0 {
		return nil, fmt.Errorf("no online node has capacity for %d MB RAM / %d MB disk", memoryMB, storageMB)
	}
	counts := map[string]int{}
	if spreadGroup != "" {
		counts = s.spreadGroupCounts(spreadGroup)
	}
	best := candidates[0]
	bestScore := placementScore(best)
	bestCount := counts[best.ID]
	for _, c := range candidates[1:] {
		count := counts[c.ID]
		score := placementScore(c)
		// Spread dominates: a node with fewer group members wins even if it is
		// fuller. Only equal counts fall back to the least-allocated rule.
		if count < bestCount || (count == bestCount && score < bestScore) {
			best, bestScore, bestCount = c, score, count
		}
	}
	if best.ID == self {
		return nil, nil
	}
	return best, nil
}

// spreadGroupCounts counts the VMs in a spread group by owning node. It uses
// the registry rather than asking every peer, which is exact for VMs created
// through this front door: their shadow records carry the group label.
func (s *HTTPServer) spreadGroupCounts(group string) map[string]int {
	counts := map[string]int{}
	if s.vmStateStorage == nil || group == "" {
		return counts
	}
	vms, err := s.vmStateStorage.LoadAllVMs()
	if err != nil {
		return counts
	}
	for _, vm := range vms {
		if vm == nil || vm.Metadata.Labels["spread_group"] != group {
			continue
		}
		node := vm.NodeID
		if node == "" {
			node = s.selfNodeID()
		}
		counts[node]++
	}
	return counts
}

// placementScore ranks a node by how full its memory is; lower is emptier.
func placementScore(n *storage.NodeRecord) float64 {
	if n.MemoryMBTotal <= 0 {
		return 1
	}
	return float64(n.MemoryMBUsed) / float64(n.MemoryMBTotal)
}

// proxyCreateToNode forwards a create request to the node placement chose and
// streams its response back untouched, so the caller sees exactly what the
// owning node answered (including its errors). The front door also keeps a
// shadow record: that is what lets /vms list the VM and lets the proxy find
// its owner without asking every peer on every request.
func (s *HTTPServer) proxyCreateToNode(w http.ResponseWriter, r *http.Request, node *storage.NodeRecord, body []byte, spreadGroup string) {
	log.Printf("🖥️  placing VM on node %s (%s)", node.ID, node.Endpoint)

	req, err := http.NewRequest(http.MethodPost, node.Endpoint+"/vms", bytes.NewReader(body))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(forwardedHeader, "1")
	if node.Token != "" {
		req.Header.Set("X-Migration-Token", node.Token)
	}
	client := &http.Client{Timeout: 3 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		http.Error(w, fmt.Sprintf("node %s is unreachable: %v", node.ID, err), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		http.Error(w, fmt.Sprintf("node %s: reading response: %v", node.ID, err), http.StatusBadGateway)
		return
	}

	if resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK {
		var created struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(respBody, &created) == nil && created.ID != "" {
			s.recordRemoteVM(created.ID, node.ID, spreadGroup)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Vmlet-Node", node.ID)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBody)
}

// recordRemoteVM stores a shadow record for a VM another node owns. AutoStart
// is deliberately false: the owning node starts and restarts it, and this
// process must never boot a second copy on its own chassis.
func (s *HTTPServer) recordRemoteVM(vmID, nodeID, spreadGroup string) {
	labels := map[string]string{}
	if spreadGroup != "" {
		// Placement on later creates counts this shadow, so the group must be
		// recorded here, not only on the owning node.
		labels["spread_group"] = spreadGroup
	}
	s.setVM(vmID, &models.MicroVMInstance{
		ID:     vmID,
		NodeID: nodeID,
		Status: models.MicroVMStatusCreating,
		Metadata: models.MicroVMMetadata{
			CreatedAt: time.Now(),
			AutoStart: false,
			Labels:    labels,
		},
	})
	s.persistVMState()
}

// vmPathPattern matches /vms/{id} and everything below it, but not /vms itself.
var vmPathPattern = regexp.MustCompile(`^/vms/([^/]+)(/.*)?$`)

// proxyVMRequests routes a VM's requests to the node that owns it. It wraps
// the whole router rather than individual handlers: there are ~40 VM
// endpoints, and the rule is the same for all of them. Requests for local VMs
// fall straight through, so single-node behaviour is byte-for-byte unchanged.
func (s *HTTPServer) proxyVMRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(forwardedHeader) != "" {
			next.ServeHTTP(w, r)
			return
		}
		match := vmPathPattern.FindStringSubmatch(r.URL.Path)
		if match == nil {
			next.ServeHTTP(w, r)
			return
		}
		vmID := match[1]
		// /vms/import is a collection action, not a VM, and "import" is not a
		// legal VM id to look up on a peer.
		if vmID == "import" {
			next.ServeHTTP(w, r)
			return
		}

		if vm, ok := s.getVM(vmID); ok {
			if s.ownsVM(vm) {
				next.ServeHTTP(w, r)
				return
			}
			node := s.nodeByID(vm.NodeID)
			if node == nil {
				http.Error(w, fmt.Sprintf("VM %s belongs to node %q, which is no longer registered", vmID, vm.NodeID), http.StatusBadGateway)
				return
			}
			if r.Method == http.MethodDelete && match[2] == "" {
				// Deleting on the owner must also retire the front door's
				// shadow record, or the VM keeps appearing in /vms forever.
				cw := &statusCaptureWriter{ResponseWriter: w}
				s.proxyToNode(cw, r, node)
				if cw.status == http.StatusOK || cw.status == http.StatusNoContent {
					s.forgetRemoteVM(vmID)
				}
				return
			}
			s.proxyToNode(w, r, node)
			return
		}

		// Unknown locally. Ask the peers before declaring it missing: the
		// caller may be using the front door for a VM created directly on a
		// node (or created before this front door recorded it).
		if node := s.findOwnerNode(vmID); node != nil {
			s.proxyToNode(w, r, node)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *HTTPServer) nodeByID(id string) *storage.NodeRecord {
	if s.vmStateStorage == nil {
		return nil
	}
	n, err := s.vmStateStorage.GetNode(id)
	if err != nil || n == nil {
		return nil
	}
	return n
}

// findOwnerNode asks each online peer whether it owns a VM. A 200 means yes.
func (s *HTTPServer) findOwnerNode(vmID string) *storage.NodeRecord {
	if s.vmStateStorage == nil {
		return nil
	}
	peers, err := s.vmStateStorage.ListNodes()
	if err != nil {
		return nil
	}
	for _, n := range peers {
		if n.ID == s.selfNodeID() {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.Endpoint+"/vms/"+vmID, nil)
		if err != nil {
			cancel()
			continue
		}
		req.Header.Set(forwardedHeader, "1")
		if n.Token != "" {
			req.Header.Set("X-Migration-Token", n.Token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			cancel()
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		cancel()
		if resp.StatusCode == http.StatusOK {
			return n
		}
	}
	return nil
}

// proxyToNode reverse-proxies one request to a peer, preserving the method,
// path, query and body. Streaming responses (console follow, log tails) work
// because httputil.ReverseProxy flushes as data arrives.
func (s *HTTPServer) proxyToNode(w http.ResponseWriter, r *http.Request, node *storage.NodeRecord) {
	target, err := url.Parse(node.Endpoint)
	if err != nil {
		http.Error(w, fmt.Sprintf("node %s has an invalid endpoint: %v", node.ID, err), http.StatusBadGateway)
		return
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	originalDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		originalDirector(req)
		req.Header.Set(forwardedHeader, "1")
		if node.Token != "" {
			req.Header.Set("X-Migration-Token", node.Token)
		}
		// The caller's Host is this front door; the peer should see its own.
		req.Host = target.Host
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		log.Printf("nodes: proxy %s %s to %s failed: %v", r.Method, r.URL.Path, node.ID, err)
		http.Error(w, fmt.Sprintf("node %s is unreachable: %v", node.ID, err), http.StatusBadGateway)
	}
	proxy.ServeHTTP(w, r)
}

// replicateNetworkToPeers pushes a VPC definition to every registered peer.
//
// The OVN Northbound DB is shared, so the logical switch already exists for
// every node; what a peer lacks is the local row holding the CIDR, gateway and
// DNS servers it needs to allocate an address. Without this, a VM placed on a
// peer was attached to that node's default network instead of the VPC the
// caller asked for. Replication is best-effort: a peer that is down is logged
// and caught up the next time it registers or a network is created.
func (s *HTTPServer) replicateNetworkToPeers(nw *models.Network) {
	if s.vmStateStorage == nil || nw == nil {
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
		if err := s.pushNetworkToNode(n, nw); err != nil {
			log.Printf("nodes: cannot replicate network %s to %s: %v", nw.Name, n.ID, err)
			continue
		}
		log.Printf("🌐 replicated VPC %s (%s) to node %s", nw.Name, nw.CIDR, n.ID)
	}
}

// syncNetworksToNode sends every VPC this node knows to one peer. It runs when
// a peer is registered, so a node joining an existing cluster starts with the
// full set rather than only the VPCs created after it arrived.
func (s *HTTPServer) syncNetworksToNode(node *storage.NodeRecord) {
	if s.vmStateStorage == nil || node == nil {
		return
	}
	nets, err := s.vmStateStorage.LoadAllNetworksWithSubnets()
	if err != nil {
		log.Printf("nodes: cannot load networks for %s: %v", node.ID, err)
		return
	}
	for _, nw := range nets {
		if err := s.pushNetworkToNode(node, nw); err != nil {
			log.Printf("nodes: cannot sync network %s to %s: %v", nw.Name, node.ID, err)
			continue
		}
		for i := range nw.Subnets {
			if err := s.pushSubnetToNode(node, nw.ID, &nw.Subnets[i]); err != nil {
				log.Printf("nodes: cannot sync subnet %s to %s: %v", nw.Subnets[i].Name, node.ID, err)
			}
		}
	}
}

// replicateNetworkDeleteToPeers removes a deleted VPC from every registered
// peer. Creates were replicated but deletes were not, so a peer kept serving a
// VPC that no longer existed on the node that owned it — and, worse, kept
// programming its OVN topology on the next reconcile.
func (s *HTTPServer) replicateNetworkDeleteToPeers(networkID string) {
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
		if err := s.deleteNetworkOnNode(n, networkID); err != nil {
			fmt.Printf("nodes: cannot delete network %s on %s: %v\n", networkID, n.ID, err)
		}
	}
}

// deleteNetworkOnNode asks a peer to forget a VPC. Deleting a VPC that is
// already absent is success, so a retry after a partial failure is safe.
func (s *HTTPServer) deleteNetworkOnNode(node *storage.NodeRecord, networkID string) error {
	return s.subnetPeerRequest(node, http.MethodDelete,
		node.Endpoint+"/networks/"+networkID, nil,
		http.StatusOK, http.StatusNotFound)
}

func (s *HTTPServer) pushNetworkToNode(node *storage.NodeRecord, nw *models.Network) error {
	body, err := json.Marshal(map[string]interface{}{
		"id":          nw.ID,
		"name":        nw.Name,
		"cidr":        nw.CIDR,
		"gateway":     nw.Gateway,
		"dns_servers": nw.DNSServers,
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, node.Endpoint+"/networks", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	// Marks this as a replica: the peer stores it and does not replicate on.
	req.Header.Set(forwardedHeader, "1")
	if node.Token != "" {
		req.Header.Set("X-Migration-Token", node.Token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	return nil
}

// statusCaptureWriter records the status a proxied response returned. It is
// only used for plain request/response calls (never for streaming or
// WebSocket paths, which need the original writer's Flusher/Hijacker).
type statusCaptureWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusCaptureWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

// forgetRemoteVM drops a shadow record once the owning node no longer has the
// VM, together with its cached view.
func (s *HTTPServer) forgetRemoteVM(vmID string) {
	s.deleteVMEntry(vmID)
	s.invalidateVMCache(vmID)
	if s.vmStateStorage != nil {
		_ = s.vmStateStorage.DeleteVM(vmID)
	}
	log.Printf("nodes: removed shadow record for remote VM %s", vmID)
}

// fetchRemoteVMStatus asks the owning node for a VM's live status, so a
// cluster-wide list reflects reality instead of the front door's shadow
// record. A nil status means the owner could not be reached; gone means the
// owner answered 404, so the VM no longer exists anywhere.
func (s *HTTPServer) fetchRemoteVMStatus(vm *models.MicroVMInstance) (status *VMStatusResponse, gone bool) {
	node := s.nodeByID(vm.NodeID)
	if node == nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, node.Endpoint+"/vms/"+vm.ID, nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set(forwardedHeader, "1")
	if node.Token != "" {
		req.Header.Set("X-Migration-Token", node.Token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		s.forgetRemoteVM(vm.ID)
		return nil, true
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil, false
	}
	var parsed VMStatusResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&parsed); err != nil {
		return nil, false
	}
	return &parsed, false
}
