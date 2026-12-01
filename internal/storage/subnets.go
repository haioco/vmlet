package storage

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/haioco/vmlet/internal/models"
)

const subnetColumns = `id, network_id, name, cidr, gateway, dns_servers, created_at`

// SaveSubnet creates or updates an additional VPC subnet. Replication between
// nodes sends the same id, making this operation idempotent.
func (s *SQLiteStorage) SaveSubnet(subnet *models.Subnet) error {
	dns, err := json.Marshal(subnet.DNSServers)
	if err != nil {
		return fmt.Errorf("failed to marshal subnet DNS servers: %w", err)
	}
	_, err = s.db.Exec(`
	INSERT INTO subnets (`+subnetColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(id) DO UPDATE SET
		network_id=excluded.network_id, name=excluded.name, cidr=excluded.cidr,
		gateway=excluded.gateway, dns_servers=excluded.dns_servers`,
		subnet.ID, subnet.NetworkID, subnet.Name, subnet.CIDR, subnet.Gateway,
		string(dns), subnet.CreatedAt)
	if err != nil {
		return fmt.Errorf("failed to save subnet %s: %w", subnet.ID, err)
	}
	return nil
}

// LoadSubnet loads one subnet, or returns (nil, nil) when it does not exist.
func (s *SQLiteStorage) LoadSubnet(id string) (*models.Subnet, error) {
	row := s.db.QueryRow(`SELECT `+subnetColumns+` FROM subnets WHERE id = ?`, id)
	subnet, err := scanSubnet(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to load subnet %s: %w", id, err)
	}
	return subnet, nil
}

// LoadSubnets lists a VPC's additional subnets. An empty networkID lists all.
func (s *SQLiteStorage) LoadSubnets(networkID string) ([]models.Subnet, error) {
	query := `SELECT ` + subnetColumns + ` FROM subnets`
	args := []interface{}{}
	if networkID != "" {
		query += ` WHERE network_id = ?`
		args = append(args, networkID)
	}
	query += ` ORDER BY created_at, id`

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list subnets: %w", err)
	}
	defer rows.Close()

	var subnets []models.Subnet
	for rows.Next() {
		subnet, err := scanSubnet(rows)
		if err != nil {
			return nil, err
		}
		subnets = append(subnets, *subnet)
	}
	return subnets, rows.Err()
}

// LoadAllNetworksWithSubnets loads every VPC together with its additional
// subnets. The backend needs the complete set before it reconciles a topology:
// a VPC loaded without its subnets would have those segments pruned.
func (s *SQLiteStorage) LoadAllNetworksWithSubnets() ([]*models.Network, error) {
	nets, err := s.LoadAllNetworks()
	if err != nil {
		return nil, err
	}
	for _, n := range nets {
		subnets, err := s.LoadSubnets(n.ID)
		if err != nil {
			return nil, err
		}
		n.Subnets = subnets
	}
	return nets, nil
}

// DeleteSubnet removes an additional subnet. It is a no-op when already absent.
func (s *SQLiteStorage) DeleteSubnet(id string) error {
	_, err := s.db.Exec(`DELETE FROM subnets WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("failed to delete subnet %s: %w", id, err)
	}
	return nil
}

type subnetScanner interface {
	Scan(dest ...interface{}) error
}

func scanSubnet(scanner subnetScanner) (*models.Subnet, error) {
	var subnet models.Subnet
	var dns string
	var createdAt sql.NullTime
	if err := scanner.Scan(&subnet.ID, &subnet.NetworkID, &subnet.Name,
		&subnet.CIDR, &subnet.Gateway, &dns, &createdAt); err != nil {
		return nil, err
	}
	if dns != "" {
		if err := json.Unmarshal([]byte(dns), &subnet.DNSServers); err != nil {
			return nil, fmt.Errorf("invalid DNS servers on subnet %s: %w", subnet.ID, err)
		}
	}
	if createdAt.Valid {
		subnet.CreatedAt = createdAt.Time
	} else {
		subnet.CreatedAt = time.Time{}
	}
	return &subnet, nil
}
