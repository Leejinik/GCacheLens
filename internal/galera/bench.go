package galera

import (
	"context"
	"fmt"
	"time"
)

// BenchResult records one kill→(grow gap)→rejoin→measure trial.
type BenchResult struct {
	Mode       string `json:"mode"` // "ist" | "sst"
	Victim     string `json:"victim"`
	Donor      string `json:"donor"`

	VictimSeqnoAtKill int64 `json:"victimSeqnoAtKill"`
	TargetGapSeqno    int64 `json:"targetGapSeqno"`
	ActualGapSeqno    int64 `json:"actualGapSeqno"`
	GCacheSizeBytes   int64 `json:"gcacheSizeBytes"`

	Recovery RecoveryResult `json:"recovery"`
}

// TrialOptions parameterise a single benchmark trial.
type TrialOptions struct {
	Victim string
	Donor  string // empty → auto-pick a live node
	Mode   RejoinMode

	// TargetGapSeqno: after stopping the victim, wait until the donor advances
	// this many seqno (operator drives real load meanwhile) before rejoining.
	// 0 → rejoin immediately (no wait).
	TargetGapSeqno int64
	GrowTimeout    time.Duration // max wait for the gap to grow
	RecoverTimeout time.Duration // max wait for Synced after start
}

// RunTrial performs one full benchmark trial. Destructive — requires TestOnly.
func (c *Client) RunTrial(ctx context.Context, o TrialOptions) (BenchResult, error) {
	if err := c.requireTestOnly(); err != nil {
		return BenchResult{}, err
	}
	if o.RecoverTimeout == 0 {
		o.RecoverTimeout = 30 * time.Minute
	}
	if o.GrowTimeout == 0 {
		o.GrowTimeout = 30 * time.Minute
	}
	donor := o.Donor
	if donor == "" {
		live, err := c.FirstLiveNode()
		if err != nil {
			return BenchResult{}, err
		}
		if live == o.Victim {
			for _, n := range c.prof.Nodes {
				if n.Name != o.Victim && n.Role != "garb" {
					live = n.Name
					break
				}
			}
		}
		donor = live
	}
	if donor == o.Victim {
		return BenchResult{}, fmt.Errorf("donor and victim must differ")
	}

	res := BenchResult{Mode: string(o.Mode), Victim: o.Victim, Donor: donor, TargetGapSeqno: o.TargetGapSeqno}

	// Capture victim position before stopping.
	vSt := c.ReadStatus(ctx, o.Victim)
	if !vSt.Reachable {
		return res, fmt.Errorf("victim %s unreachable before trial: %s", o.Victim, vSt.Err)
	}
	res.VictimSeqnoAtKill = vSt.LastCommitted

	dSt := c.ReadStatus(ctx, donor)
	res.GCacheSizeBytes = dSt.GCache.EffectiveSizeBytes()

	// Baseline error-log position so MeasureRecovery only scans rejoin lines.
	baseline, err := c.errorLogLineCount(ctx, o.Victim)
	if err != nil {
		return res, fmt.Errorf("read error-log baseline: %w", err)
	}

	if err := c.StopVictim(ctx, o.Victim, o.Mode); err != nil {
		return res, err
	}

	// Grow the gap (operator drives real load) until target reached.
	if o.TargetGapSeqno > 0 {
		if err := c.waitForGap(ctx, donor, res.VictimSeqnoAtKill, o.TargetGapSeqno, o.GrowTimeout); err != nil {
			return res, err
		}
	}
	if g, err := c.LiveGap(ctx, donor, res.VictimSeqnoAtKill); err == nil {
		res.ActualGapSeqno = g.GapSeqno
	}

	if err := c.StartVictim(ctx, o.Victim); err != nil {
		return res, err
	}
	rec, err := c.MeasureRecovery(ctx, o.Victim, baseline, o.RecoverTimeout)
	res.Recovery = rec
	return res, err
}

// waitForGap polls the donor until it advances `target` seqno beyond the frozen
// victim position.
func (c *Client) waitForGap(ctx context.Context, donor string, victimSeqno, target int64, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		g, err := c.LiveGap(ctx, donor, victimSeqno)
		if err == nil && g.GapSeqno >= target {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return fmt.Errorf("timeout: gap이 %d seqno 까지 자라지 않음 (load를 더 넣으세요)", target)
}

// GCacheRecommendation sizes gcache for a site from its measured write rate.
type GCacheRecommendation struct {
	BytesPerHour     float64 `json:"bytesPerHour"`
	TargetHours      float64 `json:"targetHours"`
	MarginFactor     float64 `json:"marginFactor"`
	RecommendedBytes int64   `json:"recommendedBytes"`
}

// RecommendGCache returns gcache.size = bytes/hr × target outage hours × margin.
// This is the IST-window floor; the IST↔SST crossover from RunTrial sweeps gives
// the practical upper bound (beyond which SST is faster anyway).
func RecommendGCache(bytesPerHour, targetHours, marginFactor float64) GCacheRecommendation {
	if marginFactor <= 0 {
		marginFactor = 1.3
	}
	return GCacheRecommendation{
		BytesPerHour:     bytesPerHour,
		TargetHours:      targetHours,
		MarginFactor:     marginFactor,
		RecommendedBytes: int64(bytesPerHour * targetHours * marginFactor),
	}
}
