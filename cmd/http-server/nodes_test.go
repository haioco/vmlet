package main

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/haioco/vmlet/internal/models"
	"github.com/haioco/vmlet/internal/storage"
)

func TestNodeHasCapacity(t *testing.T) {
	node := &storage.NodeRecord{
		ID: "n1", VCPUsTotal: 8, VCPUsUsed: 4,
		MemoryMBTotal: 8192, MemoryMBUsed: 4096,
		StorageMBTotal: 100000, StorageMBUsed: 1000,
	}
	if !nodeHasCapacity(node, 2, 1024, 5000) {
		t.Error("a half-empty node refused a small VM")
	}
	if nodeHasCapacity(node, 2, 4096, 5000) {
		t.Error("accepted a VM that leaves no headroom for the host")
	}
	if nodeHasCapacity(node, 8, 1024, 5000) {
		t.Error("accepted more vCPUs than the node has free")
	}
	if nodeHasCapacity(node, 2, 1024, 200000) {
		t.Error("accepted more disk than the node has free")
	}
	// Unknown totals must not block placement: a node whose probe failed
	// would otherwise never receive another VM.
	unknown := &storage.NodeRecord{ID: "n2"}
	if !nodeHasCapacity(unknown, 2, 1024, 5000) {
		t.Error("a node with unknown capacity was rejected outright")
	}
}

func TestVMPathPattern(t *testing.T) {
	cases := map[string]string{
		"/vms":                      "",
		"/vms/lab-vm-6":             "lab-vm-6",
		"/vms/lab-vm-6/start":       "lab-vm-6",
		"/vms/lab-vm-6/console/log": "lab-vm-6",
		"/nodes":                    "",
	}
	for path, want := range cases {
		got := vmPathPattern.FindStringSubmatch(path)
		if want == "" {
			if got != nil {
				t.Errorf("%s: matched %q, want no match", path, got[1])
			}
			continue
		}
		if got == nil || got[1] != want {
			t.Errorf("%s: got %v, want id %q", path, got, want)
		}
	}
}

func newTestServer(t *testing.T) *HTTPServer {
	t.Helper()
	st, err := storage.NewSQLiteStorage(filepath.Join(t.TempDir(), "nodes.db"))
	if err != nil {
		t.Fatalf("sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &HTTPServer{
		vms:            map[string]*models.MicroVMInstance{},
		vmStateStorage: st,
		nodeDomain:     "laptop-a",
	}
}

func TestChoosePlacementNodeExplicitSelf(t *testing.T) {
	s := newTestServer(t)
	node, err := s.choosePlacementNode("laptop-a", 1, 512, 1024)
	if err != nil {
		t.Fatalf("placing on self failed: %v", err)
	}
	if node != nil {
		t.Errorf("self placement returned remote node %q; nil means local", node.ID)
	}
}

func TestChoosePlacementNodeUnknownNode(t *testing.T) {
	s := newTestServer(t)
	if _, err := s.choosePlacementNode("no-such-node", 1, 512, 1024); err == nil {
		t.Error("an unknown node id was accepted")
	}
}

func TestChoosePlacementNodeRefusesOfflinePeer(t *testing.T) {
	s := newTestServer(t)
	peer := &storage.NodeRecord{
		ID: "laptop-b", Endpoint: "http://127.0.0.1:8081",
		// One hour without a heartbeat is not a node to place work on.
		LastSeen: time.Now().Add(-time.Hour),
	}
	if err := s.vmStateStorage.UpsertNode(peer); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if _, err := s.choosePlacementNode("laptop-b", 1, 512, 1024); err == nil {
		t.Error("placement accepted a peer that has not heartbeat in an hour")
	}
}

func TestChoosePlacementNodeAcceptsOnlinePeer(t *testing.T) {
	s := newTestServer(t)
	peer := &storage.NodeRecord{
		ID: "laptop-b", Endpoint: "http://127.0.0.1:8081", LastSeen: time.Now(),
	}
	if err := s.vmStateStorage.UpsertNode(peer); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	node, err := s.choosePlacementNode("laptop-b", 1, 512, 1024)
	if err != nil {
		t.Fatalf("online peer rejected: %v", err)
	}
	if node == nil || node.ID != "laptop-b" {
		t.Errorf("got %+v, want laptop-b", node)
	}
}

// A shadow record for a remote VM must never count against this node's own
// capacity, or the front door fills itself up with other nodes' work.
func TestLocalNodeInfoIgnoresRemoteVMs(t *testing.T) {
	s := newTestServer(t)
	s.setVM("local-1", &models.MicroVMInstance{
		ID: "local-1", NodeID: "laptop-a", Status: models.MicroVMStatusRunning,
		Resources: models.ResourceSpecs{VCPUs: 2, MemoryMB: 2048, StorageMB: 10240},
	})
	s.setVM("remote-1", &models.MicroVMInstance{
		ID: "remote-1", NodeID: "laptop-b", Status: models.MicroVMStatusRunning,
		Resources: models.ResourceSpecs{VCPUs: 4, MemoryMB: 8192, StorageMB: 51200},
	})

	info := s.localNodeInfo()
	if info.VCPUsUsed != 2 || info.MemoryMBUsed != 2048 || info.StorageMBUsed != 10240 {
		t.Errorf("used = %d vcpu / %d MB / %d MB; want only the local VM's 2 / 2048 / 10240",
			info.VCPUsUsed, info.MemoryMBUsed, info.StorageMBUsed)
	}
}

// Two vmlet processes on one host must not produce the same unit name.
func TestVMUnitPrefixDefaultsToManagerTemplate(t *testing.T) {
	if vmUnitPrefix != "firecracker-vm@" {
		t.Errorf("vmUnitPrefix = %q; the default must stay firecracker-vm@ or existing units are orphaned", vmUnitPrefix)
	}
}

// Records written before nodes had identities say "local-node". Configuring a
// node id on such an install must not turn the node's own VMs into remote
// ones: the front door would proxy them to a node that does not exist and
// stop auto-starting them.
func TestOwnsVMTreatsLegacyRecordsAsLocal(t *testing.T) {
	s := newTestServer(t) // node id laptop-a

	for _, id := range []string{"", "local-node", "laptop-a"} {
		if !s.ownsVM(&models.MicroVMInstance{NodeID: id}) {
			t.Errorf("node_id %q should be local on a node with no such peer", id)
		}
	}
	if s.ownsVM(&models.MicroVMInstance{NodeID: "laptop-b"}) {
		t.Error("a VM owned by laptop-b was claimed by laptop-a")
	}
}
