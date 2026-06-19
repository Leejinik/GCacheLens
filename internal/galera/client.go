// Package galera holds the Wails-independent core: reading cluster state,
// predicting IST vs SST, measuring throughput / per-operation cost, and
// (Phase 2) driving failover benchmarks over SSH.
package galera

import (
	"database/sql"
	"fmt"
	"sync"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"galera-tester/internal/profile"
)

// Client owns a *sql.DB per node for a single cluster profile. The same
// instance is shared by the predictor, throughput meter and op-cost recorder.
type Client struct {
	prof profile.Profile

	mu  sync.Mutex
	dbs map[string]*sql.DB // keyed by node name
}

// NewClient builds a Client for the given profile. No connections are opened
// until a node is first used.
func NewClient(p profile.Profile) *Client {
	return &Client{prof: p, dbs: map[string]*sql.DB{}}
}

// Profile returns the underlying profile.
func (c *Client) Profile() profile.Profile { return c.prof }

func (c *Client) dsn(n profile.Node) string {
	addr := fmt.Sprintf("%s:%d", n.Host, n.MySQLPort)
	return fmt.Sprintf("%s:%s@tcp(%s)/?timeout=5s&readTimeout=5s&writeTimeout=5s&parseTime=true",
		c.prof.MySQL.User, c.prof.MySQL.Password, addr)
}

// DB returns (lazily opening) the *sql.DB for the named node.
func (c *Client) DB(nodeName string) (*sql.DB, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if db, ok := c.dbs[nodeName]; ok {
		return db, nil
	}
	n, ok := c.prof.NodeByName(nodeName)
	if !ok {
		return nil, fmt.Errorf("node %q not in profile", nodeName)
	}
	db, err := sql.Open("mysql", c.dsn(n))
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", nodeName, err)
	}
	db.SetConnMaxLifetime(5 * time.Minute)
	db.SetMaxOpenConns(4)
	c.dbs[nodeName] = db
	return db, nil
}

// FirstLiveNode returns the name of the first node that answers a ping. Used as
// a default donor/observer when the caller does not specify one.
func (c *Client) FirstLiveNode() (string, error) {
	var lastErr error
	for _, n := range c.prof.Nodes {
		if n.Role == "garb" {
			continue // arbitrator has no SQL endpoint
		}
		db, err := c.DB(n.Name)
		if err != nil {
			lastErr = err
			continue
		}
		if err := db.Ping(); err != nil {
			lastErr = err
			continue
		}
		return n.Name, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no SQL-capable nodes in profile")
	}
	return "", lastErr
}

// Close releases all pooled connections.
func (c *Client) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for name, db := range c.dbs {
		_ = db.Close()
		delete(c.dbs, name)
	}
}
