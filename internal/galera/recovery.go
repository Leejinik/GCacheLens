package galera

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// RecoveryResult is the outcome of one rejoin: which transfer method actually
// ran and how long until the node was Synced.
type RecoveryResult struct {
	Method   string        `json:"method"` // "IST" | "SST" | "unknown"
	Synced   bool          `json:"synced"`
	Duration time.Duration `json:"durationNs"`
	Seconds  float64       `json:"seconds"`
	Evidence string        `json:"evidence"` // matching log line(s)
}

var istMarkers = []string{
	"Receiving IST", "IST received", "Prepared IST", "IST first seqno",
	"streaming IST", "Receiving IST:",
}
var sstMarkers = []string{
	"wsrep_sst_mariabackup", "Initiating SST", "Running: 'wsrep_sst",
	"method 'mariabackup'", "State transfer required",
}

// detectMethodFromLog scans error-log text for IST/SST evidence. IST markers win
// when both appear (SST "State transfer required" is logged before either path).
func detectMethodFromLog(text string) (string, string) {
	var sstHit string
	for _, line := range strings.Split(text, "\n") {
		for _, m := range istMarkers {
			if strings.Contains(line, m) {
				return "IST", strings.TrimSpace(line)
			}
		}
		if sstHit == "" {
			for _, m := range sstMarkers {
				if strings.Contains(line, m) {
					sstHit = strings.TrimSpace(line)
				}
			}
		}
	}
	if sstHit != "" {
		return "SST", sstHit
	}
	return "unknown", ""
}

// errorLogLineCount returns the current line count of the node's error log, used
// as a baseline so we only scan lines produced during the rejoin.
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

// MeasureRecovery starts the victim (caller must have stopped it) and polls until
// it reports Synced or the timeout elapses, detecting IST vs SST from the log.
//
// baselineLine is the error-log line count captured *before* StartVictim so only
// rejoin lines are scanned.
func (c *Client) MeasureRecovery(ctx context.Context, victim string, baselineLine int, timeout time.Duration) (RecoveryResult, error) {
	start := time.Now()
	deadline := start.Add(timeout)
	res := RecoveryResult{Method: "unknown"}

	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			res.Duration = time.Since(start)
			res.Seconds = res.Duration.Seconds()
			return res, ctx.Err()
		case <-time.After(2 * time.Second):
		}

		// Detect method from new log lines (best-effort; ignore transient errors).
		if res.Method == "unknown" {
			if txt, err := c.errorLogSince(ctx, victim, baselineLine); err == nil {
				if m, ev := detectMethodFromLog(txt); m != "unknown" {
					res.Method, res.Evidence = m, ev
				}
			}
		}

		// Check SQL liveness/state.
		st := c.ReadStatus(ctx, victim)
		if st.Reachable && st.Ready && strings.EqualFold(st.LocalStateComment, "Synced") {
			res.Synced = true
			res.Duration = time.Since(start)
			res.Seconds = res.Duration.Seconds()
			return res, nil
		}
	}
	res.Duration = time.Since(start)
	res.Seconds = res.Duration.Seconds()
	return res, fmt.Errorf("timeout: 노드가 %s 안에 Synced 되지 않음 (method=%s)", timeout, res.Method)
}
