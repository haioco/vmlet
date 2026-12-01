package main

import (
	"path/filepath"
	"testing"

	"github.com/haioco/vmlet/internal/models"
	"github.com/haioco/vmlet/internal/storage"
)

func TestCIDROverlaps(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"10.0.0.0/24", "10.0.0.128/25", true},
		{"10.0.0.0/24", "10.0.1.0/24", false},
		{"10.90.0.0/24", "10.0.0.0/8", true},
		{"192.168.1.0/24", "10.0.0.0/24", false},
	}
	for _, tc := range cases {
		if got := cidrOverlaps(tc.a, tc.b); got != tc.want {
			t.Errorf("cidrOverlaps(%s, %s) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

// A second subnet must not collide with the VPC's primary subnet, a sibling, or
// another VPC on the same shared router/NB — all of them would make address
// allocation and routing ambiguous.
func TestValidateSubnet(t *testing.T) {
	st, err := storage.NewSQLiteStorage(filepath.Join(t.TempDir(), "vms-state.db"))
	if err != nil {
		t.Fatalf("NewSQLiteStorage: %v", err)
	}
	defer st.Close()

	alpha := &models.Network{ID: "n1", Name: "alpha", CIDR: "10.90.0.0/24", Gateway: "10.90.0.1"}
	beta := &models.Network{ID: "n2", Name: "beta", CIDR: "10.92.0.0/24", Gateway: "10.92.0.1"}
	for _, n := range []*models.Network{alpha, beta} {
		if err := st.SaveNetwork(n); err != nil {
			t.Fatalf("SaveNetwork: %v", err)
		}
	}
	if err := st.SaveSubnet(&models.Subnet{
		ID: "sn1", NetworkID: "n1", Name: "backend", CIDR: "10.91.0.0/24", Gateway: "10.91.0.1",
	}); err != nil {
		t.Fatalf("SaveSubnet: %v", err)
	}
	s := &HTTPServer{vmStateStorage: st}

	ok := &models.Subnet{ID: "sn2", NetworkID: "n1", Name: "frontend", CIDR: "10.93.0.0/24"}
	if err := s.validateSubnet(alpha, ok); err != nil {
		t.Fatalf("valid subnet rejected: %v", err)
	}
	if ok.Gateway != "10.93.0.1" {
		t.Errorf("gateway default = %q, want first usable", ok.Gateway)
	}

	bad := []*models.Subnet{
		{ID: "x1", Name: "over-primary", CIDR: "10.90.0.0/25"},
		{ID: "x2", Name: "over-sibling", CIDR: "10.91.0.0/25"},
		{ID: "x3", Name: "over-other-vpc", CIDR: "10.92.0.0/24"},
		{ID: "x4", Name: "backend", CIDR: "10.94.0.0/24"},
		{ID: "x5", Name: "bad-gateway", CIDR: "10.95.0.0/24", Gateway: "10.96.0.1"},
	}
	for _, sub := range bad {
		if err := s.validateSubnet(alpha, sub); err == nil {
			t.Errorf("subnet %+v was accepted", sub)
		}
	}

	// A replica of an existing subnet updates it in place and must not
	// collide with itself.
	replica := &models.Subnet{ID: "sn1", NetworkID: "n1", Name: "backend", CIDR: "10.91.0.0/24", Gateway: "10.91.0.1"}
	if err := s.validateSubnet(alpha, replica); err != nil {
		t.Errorf("replica rejected as overlapping itself: %v", err)
	}
}
