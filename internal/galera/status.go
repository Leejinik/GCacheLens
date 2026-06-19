package galera

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
)

// GCacheOptions are the gcache-related knobs parsed out of
// wsrep_provider_options. They jointly determine how far back a donor can
// serve IST — gcache.size is only one of them.
type GCacheOptions struct {
	SizeBytes     int64  `json:"sizeBytes"`     // gcache.size (ring buffer)
	SizeExplicit  bool   `json:"sizeExplicit"`  // false → Galera default (128M)
	Recover       string `json:"recover"`       // gcache.recover: yes/no
	KeepPagesSize int64  `json:"keepPagesSize"` // gcache.keep_pages_size
	PageSize      int64  `json:"pageSize"`      // gcache.page_size
}

// EffectiveSizeBytes is the byte budget retained for IST: the ring buffer plus
// any on-disk pages kept beyond it.
func (g GCacheOptions) EffectiveSizeBytes() int64 {
	return g.SizeBytes + g.KeepPagesSize
}

// NodeStatus is a point-in-time snapshot of one node's Galera state.
type NodeStatus struct {
	Node      string `json:"node"`
	Reachable bool   `json:"reachable"`
	Err       string `json:"err,omitempty"`

	Version           string `json:"version"`
	ClusterSize       int    `json:"clusterSize"`
	ClusterStatus     string `json:"clusterStatus"` // Primary / non-Primary
	ClusterStateUUID  string `json:"clusterStateUuid"`
	LocalStateComment string `json:"localStateComment"` // Synced, Donor/Desynced, ...
	Ready             bool   `json:"ready"`             // wsrep_ready

	LastCommitted   int64 `json:"lastCommitted"`   // wsrep_last_committed (S_now)
	CachedDownto    int64 `json:"cachedDownto"`    // wsrep_local_cached_downto (S_oldest)
	ReplicatedBytes int64 `json:"replicatedBytes"` // wsrep_replicated_bytes
	Replicated      int64 `json:"replicated"`      // wsrep_replicated (writeset count)

	GCache GCacheOptions `json:"gcache"`
}

// galeraDefaultGCacheBytes is the provider default when gcache.size is unset.
const galeraDefaultGCacheBytes int64 = 128 * 1024 * 1024

// ReadStatus snapshots one node by name.
func (c *Client) ReadStatus(ctx context.Context, nodeName string) NodeStatus {
	ns := NodeStatus{Node: nodeName}
	db, err := c.DB(nodeName)
	if err != nil {
		ns.Err = err.Error()
		return ns
	}
	return readStatusDB(ctx, db, ns)
}

func readStatusDB(ctx context.Context, db *sql.DB, ns NodeStatus) NodeStatus {
	if err := db.PingContext(ctx); err != nil {
		ns.Err = err.Error()
		return ns
	}
	ns.Reachable = true

	_ = db.QueryRowContext(ctx, "SELECT VERSION()").Scan(&ns.Version)

	st, err := loadStatusVars(ctx, db)
	if err != nil {
		ns.Err = err.Error()
		return ns
	}
	ns.ClusterStatus = st["wsrep_cluster_status"]
	ns.ClusterStateUUID = st["wsrep_cluster_state_uuid"]
	ns.LocalStateComment = st["wsrep_local_state_comment"]
	ns.Ready = strings.EqualFold(st["wsrep_ready"], "ON")
	ns.ClusterSize = atoiSafe(st["wsrep_cluster_size"])
	ns.LastCommitted = atoi64Safe(st["wsrep_last_committed"])
	ns.CachedDownto = atoi64Safe(st["wsrep_local_cached_downto"])
	ns.ReplicatedBytes = atoi64Safe(st["wsrep_replicated_bytes"])
	ns.Replicated = atoi64Safe(st["wsrep_replicated"])

	if opts, err := loadProviderOptions(ctx, db); err == nil {
		ns.GCache = parseGCacheOptions(opts)
	}
	return ns
}

// loadStatusVars pulls every wsrep_* status var into a map in one query.
func loadStatusVars(ctx context.Context, db *sql.DB) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, "SHOW GLOBAL STATUS LIKE 'wsrep_%'")
	if err != nil {
		return nil, fmt.Errorf("show status: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[strings.ToLower(k)] = v
	}
	return out, rows.Err()
}

func loadProviderOptions(ctx context.Context, db *sql.DB) (string, error) {
	var k, v string
	err := db.QueryRowContext(ctx,
		"SHOW GLOBAL VARIABLES LIKE 'wsrep_provider_options'").Scan(&k, &v)
	if err != nil {
		return "", err
	}
	return v, nil
}

// parseGCacheOptions extracts gcache.* knobs from the semicolon-separated
// wsrep_provider_options string, e.g.:
//
//	"base_dir = /data; gcache.size = 128M; gcache.recover = no; ..."
func parseGCacheOptions(raw string) GCacheOptions {
	g := GCacheOptions{SizeBytes: galeraDefaultGCacheBytes}
	for _, part := range strings.Split(raw, ";") {
		kv := strings.SplitN(part, "=", 2)
		if len(kv) != 2 {
			continue
		}
		key := strings.TrimSpace(kv[0])
		val := strings.TrimSpace(kv[1])
		switch key {
		case "gcache.size":
			if n, ok := parseByteSize(val); ok {
				g.SizeBytes = n
				g.SizeExplicit = true
			}
		case "gcache.recover":
			g.Recover = val
		case "gcache.keep_pages_size":
			if n, ok := parseByteSize(val); ok {
				g.KeepPagesSize = n
			}
		case "gcache.page_size":
			if n, ok := parseByteSize(val); ok {
				g.PageSize = n
			}
		}
	}
	return g
}

// parseByteSize parses values like "128M", "1G", "512K" or a plain byte count.
func parseByteSize(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	mult := int64(1)
	last := s[len(s)-1]
	switch last {
	case 'k', 'K':
		mult = 1024
		s = s[:len(s)-1]
	case 'm', 'M':
		mult = 1024 * 1024
		s = s[:len(s)-1]
	case 'g', 'G':
		mult = 1024 * 1024 * 1024
		s = s[:len(s)-1]
	case 't', 'T':
		mult = 1024 * 1024 * 1024 * 1024
		s = s[:len(s)-1]
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0, false
	}
	return int64(n * float64(mult)), true
}

func atoiSafe(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}

func atoi64Safe(s string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n
}
