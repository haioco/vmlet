package storage

import (
	"database/sql"
	"fmt"
	"time"
)

// NodeRecord is one registered vmlet node in the cluster. The front door keeps
// a row per peer so placement can pick a node and the API can route a VM's
// requests to the node that owns it.
type NodeRecord struct {
	ID             string    `json:"id"`
	Endpoint       string    `json:"endpoint"`
	Token          string    `json:"-"` // shared secret; never serialised back out
	Chassis        string    `json:"chassis,omitempty"`
	LastSeen       time.Time `json:"last_seen"`
	VCPUsTotal     int       `json:"vcpus_total"`
	VCPUsUsed      int       `json:"vcpus_used"`
	MemoryMBTotal  int64     `json:"memory_mb_total"`
	MemoryMBUsed   int64     `json:"memory_mb_used"`
	StorageMBTotal int64     `json:"storage_mb_total"`
	StorageMBUsed  int64     `json:"storage_mb_used"`
	CreatedAt      time.Time `json:"created_at"`
}

// nodeColumns is the column list shared by every node query.
const nodeColumns = `id, endpoint, token, chassis, last_seen,
	vcpus_total, vcpus_used, memory_mb_total, memory_mb_used,
	storage_mb_total, storage_mb_used, created_at`

func scanNode(row interface {
	Scan(dest ...interface{}) error
}) (*NodeRecord, error) {
	var n NodeRecord
	var lastSeen, createdAt sql.NullTime
	err := row.Scan(&n.ID, &n.Endpoint, &n.Token, &n.Chassis, &lastSeen,
		&n.VCPUsTotal, &n.VCPUsUsed, &n.MemoryMBTotal, &n.MemoryMBUsed,
		&n.StorageMBTotal, &n.StorageMBUsed, &createdAt)
	if err != nil {
		return nil, err
	}
	if lastSeen.Valid {
		n.LastSeen = lastSeen.Time
	}
	if createdAt.Valid {
		n.CreatedAt = createdAt.Time
	}
	return &n, nil
}

// UpsertNode registers or replaces a node row. The token is stored so the
// front door can authenticate to the peer without re-asking the operator.
func (s *SQLiteStorage) UpsertNode(n *NodeRecord) error {
	if n.ID == "" || n.Endpoint == "" {
		return fmt.Errorf("node needs an id and an endpoint")
	}
	_, err := s.db.Exec(`
	INSERT INTO nodes (id, endpoint, token, chassis, last_seen,
		vcpus_total, vcpus_used, memory_mb_total, memory_mb_used,
		storage_mb_total, storage_mb_used, created_at)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
	ON CONFLICT(id) DO UPDATE SET
		endpoint = excluded.endpoint,
		token = excluded.token,
		chassis = excluded.chassis,
		last_seen = excluded.last_seen,
		vcpus_total = excluded.vcpus_total,
		vcpus_used = excluded.vcpus_used,
		memory_mb_total = excluded.memory_mb_total,
		memory_mb_used = excluded.memory_mb_used,
		storage_mb_total = excluded.storage_mb_total,
		storage_mb_used = excluded.storage_mb_used`,
		n.ID, n.Endpoint, n.Token, n.Chassis, n.LastSeen,
		n.VCPUsTotal, n.VCPUsUsed, n.MemoryMBTotal, n.MemoryMBUsed,
		n.StorageMBTotal, n.StorageMBUsed)
	if err != nil {
		return fmt.Errorf("upsert node %s: %w", n.ID, err)
	}
	return nil
}

// RefreshNode updates the heartbeat and capacity columns of an existing node,
// leaving its endpoint and token alone.
func (s *SQLiteStorage) RefreshNode(n *NodeRecord) error {
	res, err := s.db.Exec(`
	UPDATE nodes SET chassis = ?, last_seen = ?,
		vcpus_total = ?, vcpus_used = ?,
		memory_mb_total = ?, memory_mb_used = ?,
		storage_mb_total = ?, storage_mb_used = ?
	WHERE id = ?`,
		n.Chassis, n.LastSeen,
		n.VCPUsTotal, n.VCPUsUsed,
		n.MemoryMBTotal, n.MemoryMBUsed,
		n.StorageMBTotal, n.StorageMBUsed,
		n.ID)
	if err != nil {
		return fmt.Errorf("refresh node %s: %w", n.ID, err)
	}
	if rows, _ := res.RowsAffected(); rows == 0 {
		return fmt.Errorf("node %s is not registered", n.ID)
	}
	return nil
}

// ListNodes returns every registered node, oldest first.
func (s *SQLiteStorage) ListNodes() ([]*NodeRecord, error) {
	rows, err := s.db.Query(`SELECT ` + nodeColumns + ` FROM nodes ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	defer rows.Close()

	var out []*NodeRecord
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// GetNode returns one node, or nil when the id is unknown.
func (s *SQLiteStorage) GetNode(id string) (*NodeRecord, error) {
	row := s.db.QueryRow(`SELECT `+nodeColumns+` FROM nodes WHERE id = ?`, id)
	n, err := scanNode(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get node %s: %w", id, err)
	}
	return n, nil
}

// DeleteNode removes a node from the registry.
func (s *SQLiteStorage) DeleteNode(id string) error {
	_, err := s.db.Exec(`DELETE FROM nodes WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete node %s: %w", id, err)
	}
	return nil
}
