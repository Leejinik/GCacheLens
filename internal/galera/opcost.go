package galera

import (
	"context"
	"time"
)

// OpCost is the replication cost of one real solution operation, captured by
// snapshotting wsrep counters before and after the operator performs it.
type OpCost struct {
	Label string `json:"label"` // e.g. "계정 생성"
	Count int    `json:"count"` // how many units the operator did (1, 10, 100)

	DeltaSeqno int64         `json:"deltaSeqno"`
	DeltaBytes int64         `json:"deltaBytes"`
	Elapsed    time.Duration `json:"elapsedNs"`

	// Per-unit cost (delta / count), the figure used for site sizing.
	SeqnoPerUnit float64 `json:"seqnoPerUnit"`
	BytesPerUnit float64 `json:"bytesPerUnit"`
}

// BeginOp snapshots the node before the operator performs an action.
func (c *Client) BeginOp(ctx context.Context, node string) (Sample, error) {
	return c.sampleNode(ctx, node)
}

// EndOp snapshots after the action and returns the captured cost.
func (c *Client) EndOp(ctx context.Context, node string, begin Sample, label string, count int) (OpCost, error) {
	end, err := c.sampleNode(ctx, node)
	if err != nil {
		return OpCost{}, err
	}
	if count <= 0 {
		count = 1
	}
	oc := OpCost{
		Label:      label,
		Count:      count,
		DeltaSeqno: end.LastCommitted - begin.LastCommitted,
		DeltaBytes: end.ReplicatedBytes - begin.ReplicatedBytes,
		Elapsed:    end.At.Sub(begin.At),
	}
	oc.SeqnoPerUnit = float64(oc.DeltaSeqno) / float64(count)
	oc.BytesPerUnit = float64(oc.DeltaBytes) / float64(count)
	return oc, nil
}

// Gap is the live distance between the cluster head and a (frozen) victim
// position — used to drive a node toward the IST threshold during a benchmark.
type Gap struct {
	Donor       string `json:"donor"`
	DonorNow    int64  `json:"donorNow"`    // S_now
	DonorOldest int64  `json:"donorOldest"` // S_oldest
	VictimSeqno int64  `json:"victimSeqno"` // frozen position

	GapSeqno        int64 `json:"gapSeqno"`        // DonorNow - VictimSeqno
	SafetyThreshold int64 `json:"safetyThreshold"` // below this → SST
	WouldSST        bool  `json:"wouldSst"`        // VictimSeqno < threshold now

	BytesPerSeqno  float64 `json:"bytesPerSeqno"`
	HeadroomBytes  int64   `json:"headroomBytes"`  // bytes left before SST
	HeadroomSeqno  int64   `json:"headroomSeqno"`  // VictimSeqno - threshold
}

// LiveGap computes the current gap of a fixed victim seqno against the donor.
// Call repeatedly (e.g. on a ticker) while the operator drives load, to watch
// the victim approach / cross the IST threshold.
func (c *Client) LiveGap(ctx context.Context, donor string, victimSeqno int64) (Gap, error) {
	st := c.ReadStatus(ctx, donor)
	if !st.Reachable {
		return Gap{}, errUnreachable(donor, st.Err)
	}
	in := PredictInput{Donor: st, VictimSeqno: victimSeqno, PositionValid: true}
	v := Predict(in)
	return Gap{
		Donor:           st.Node,
		DonorNow:        st.LastCommitted,
		DonorOldest:     st.CachedDownto,
		VictimSeqno:     victimSeqno,
		GapSeqno:        st.LastCommitted - victimSeqno,
		SafetyThreshold: v.SafetyThreshold,
		WouldSST:        v.Method == "SST",
		BytesPerSeqno:   v.BytesPerSeqno,
		HeadroomBytes:   v.HeadroomBytes,
		HeadroomSeqno:   v.HeadroomSeqno,
	}, nil
}

type unreachableError struct {
	node string
	err  string
}

func (e unreachableError) Error() string {
	return "node " + e.node + " unreachable: " + e.err
}

func errUnreachable(node, err string) error { return unreachableError{node, err} }
