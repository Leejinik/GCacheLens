package galera

import (
	"context"
	"fmt"
	"strings"
)

// RecoveryStatus is one poll of a rejoining node: where it is, and (from the
// error log) which transfer method is running.
type RecoveryStatus struct {
	Reachable    bool   `json:"reachable"`    // SQL answers (false during much of an SST)
	Ready        bool   `json:"ready"`        // wsrep_ready = ON
	State        string `json:"state"`        // wsrep_local_state_comment
	Synced       bool   `json:"synced"`       // Reachable && Ready && State == Synced
	Method       string `json:"method"`       // "IST" | "SST" | "unknown" (from log)
	Evidence     string `json:"evidence"`     // matching log line
	DataDirBytes int64  `json:"dataDirBytes"` // du -sb of datadir (live SST inflow)
}

// NICInfo is the replication-path NIC and its link speed.
type NICInfo struct {
	Iface     string `json:"iface"`
	SpeedMbit int    `json:"speedMbit"` // 0 = unknown (virtual NIC / no ethtool)
}

var istMarkers = []string{
	"Receiving IST", "IST received", "Prepared IST", "IST first seqno",
	"streaming IST", "Receiving IST:",
}
var sstMarkers = []string{
	"wsrep_sst_mariabackup", "Initiating SST", "Running: 'wsrep_sst",
	"method 'mariabackup'",
}

// istAbortMarkers mean an IST attempt was abandoned for a full SST (donor could
// not serve the requested position from its gcache). They are a decisive SST
// signal even when IST preparation was logged earlier in the same rejoin.
var istAbortMarkers = []string{
	"IST failed", "IST receiver failed", "ist sender failed",
	"Failed to prepare for incremental state transfer",
	"falling back to", "IST is not possible",
}

// detectMethodFromLog scans error-log text and returns the method that ACTUALLY
// ran. Galera frequently logs an IST attempt and then falls back to a full SST
// (the donor cannot serve the position from gcache); the old "first IST marker
// wins" rule mis-reported those as IST. Here the LAST decisive marker wins, so
// an SST/abort marker appearing after IST preparation correctly reports SST.
// "State transfer required" is intentionally NOT a marker — it is logged before
// either path is chosen and would otherwise bias the result.
func detectMethodFromLog(text string) (string, string) {
	method, evidence := "unknown", ""
	for _, line := range strings.Split(text, "\n") {
		for _, m := range sstMarkers {
			if strings.Contains(line, m) {
				method, evidence = "SST", strings.TrimSpace(line)
			}
		}
		for _, m := range istAbortMarkers {
			if strings.Contains(line, m) {
				method, evidence = "SST", strings.TrimSpace(line)
			}
		}
		for _, m := range istMarkers {
			if strings.Contains(line, m) {
				method, evidence = "IST", strings.TrimSpace(line)
			}
		}
	}
	return method, evidence
}

func (c *Client) errorLogLineCount(ctx context.Context, nodeName string) (int, error) {
	out, err := c.runSSH(ctx, nodeName, "wc -l < "+c.prof.ErrorLog+" 2>/dev/null || echo 0")
	if err != nil {
		return 0, err
	}
	return atoiSafe(strings.TrimSpace(out)), nil
}

func (c *Client) errorLogSince(ctx context.Context, nodeName string, sinceLine int) (string, error) {
	if sinceLine < 1 {
		sinceLine = 1
	}
	return c.runSSH(ctx, nodeName,
		fmt.Sprintf("tail -n +%d %s 2>/dev/null || true", sinceLine, c.prof.ErrorLog))
}

// StartRecovery captures the error-log baseline (so later scans only see rejoin
// lines), then starts mariadb on the victim. Returns the baseline line number to
// pass to PollRecovery. Destructive — requires TestOnly.
func (c *Client) StartRecovery(ctx context.Context, victim string) (int, error) {
	if err := c.requireTestOnly(); err != nil {
		return 0, err
	}
	baseline, _ := c.errorLogLineCount(ctx, victim) // best-effort
	if err := c.StartVictim(ctx, victim); err != nil {
		return baseline, err
	}
	return baseline, nil
}

// PollRecovery returns the victim's current rejoin status. Call once per second
// after StartRecovery until Synced; the caller times the wall-clock duration.
func (c *Client) PollRecovery(ctx context.Context, victim string, baselineLine int) RecoveryStatus {
	rs := RecoveryStatus{Method: "unknown"}
	if txt, err := c.errorLogSince(ctx, victim, baselineLine); err == nil {
		if m, ev := detectMethodFromLog(txt); m != "unknown" {
			rs.Method, rs.Evidence = m, ev
		}
	}
	st := c.ReadStatus(ctx, victim)
	rs.Reachable = st.Reachable
	rs.Ready = st.Ready
	rs.State = st.LocalStateComment
	rs.Synced = st.Reachable && st.Ready && strings.EqualFold(st.LocalStateComment, "Synced")

	// Live datadir size (what `watch du -s` would show) — drives the inflow rate.
	if out, err := c.runSSH(ctx, victim, "du -sb "+c.prof.DataDir+" 2>/dev/null | cut -f1"); err == nil {
		rs.DataDirBytes = atoi64Safe(strings.TrimSpace(out))
	}
	return rs
}

// DataDirSize returns the datadir size in bytes (du -sb) — the dataset an SST
// would transfer. Read-only (no TestOnly gate).
func (c *Client) DataDirSize(ctx context.Context, node string) (int64, error) {
	out, err := c.runSSH(ctx, node, "du -sb "+c.prof.DataDir+" 2>/dev/null | cut -f1")
	if err != nil {
		return 0, err
	}
	return atoi64Safe(strings.TrimSpace(out)), nil
}

// NICSpeed returns the link speed of the interface that routes to peerHost (the
// replication path), via `ethtool`. SpeedMbit is 0 when unknown (e.g. virtual
// NICs report "Unknown!").
func (c *Client) NICSpeed(ctx context.Context, node, peerHost string) (NICInfo, error) {
	cmd := "IFACE=$(ip -o route get " + peerHost +
		" 2>/dev/null | grep -oE 'dev [^ ]+' | head -1 | awk '{print $2}'); " +
		"echo \"IFACE=$IFACE\"; ethtool \"$IFACE\" 2>/dev/null | grep -i speed"
	out, err := c.runSSH(ctx, node, cmd)
	if err != nil {
		return NICInfo{}, err
	}
	var info NICInfo
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "IFACE=") {
			info.Iface = strings.TrimPrefix(line, "IFACE=")
		} else if i := strings.Index(strings.ToLower(line), "speed:"); i >= 0 {
			// e.g. "Speed: 10000Mb/s"
			val := strings.TrimSpace(line[i+len("speed:"):])
			val = strings.TrimSuffix(strings.ToLower(val), "mb/s")
			info.SpeedMbit = atoiSafe(strings.TrimSpace(val))
		}
	}
	return info, nil
}
