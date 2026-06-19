package galera

import (
	"context"
	"fmt"
	"math"
)

// safetyFactor is the gap Galera reserves so a donor does not promise IST for a
// range it may purge mid-transfer (~0.8%).
const safetyFactor = 0.008

// Verdict is the predicted recovery method for a victim node, plus the numbers
// behind the decision.
type Verdict struct {
	Method string `json:"method"` // "IST" or "SST"
	Reason string `json:"reason"`

	// Joiner (victim) side.
	Victim         string `json:"victim"`
	VictimSeqno    int64  `json:"victimSeqno"` // S_dead
	VictimUUID     string `json:"victimUuid,omitempty"`
	PositionValid  bool   `json:"positionValid"` // valid grastate position + uuid match
	SimulatedKill  bool   `json:"simulatedKill"` // true = victim is live, "if killed now"

	// Donor side.
	Donor           string `json:"donor"`
	DonorNow        int64  `json:"donorNow"`        // S_now
	DonorOldest     int64  `json:"donorOldest"`     // S_oldest (cached_downto)
	SafetyThreshold int64  `json:"safetyThreshold"` // S_oldest + window*0.008

	// Headroom = how much more the cluster can advance before the victim
	// drops out of the IST window.
	WindowSeqno   int64   `json:"windowSeqno"`   // S_now - S_oldest (cached span)
	HeadroomSeqno int64   `json:"headroomSeqno"` // VictimSeqno - SafetyThreshold
	BytesPerSeqno float64 `json:"bytesPerSeqno"` // avg writeset size implied by gcache
	HeadroomBytes int64   `json:"headroomBytes"` // bytes the cluster can write before SST

	GCache GCacheOptions `json:"gcache"`
}

// PredictInput carries the resolved joiner + donor facts for a prediction.
type PredictInput struct {
	Victim        string
	VictimSeqno   int64
	VictimUUID    string
	PositionValid bool
	SimulatedKill bool
	Donor         NodeStatus
}

// Predict applies the two-stage rule: (A) the joiner must hold a valid
// position; (B) the donor's gcache must still cover [VictimSeqno+1 .. now].
func Predict(in PredictInput) Verdict {
	d := in.Donor
	window := d.LastCommitted - d.CachedDownto
	if window < 0 {
		window = 0
	}
	threshold := d.CachedDownto + int64(math.Ceil(float64(window)*safetyFactor))

	v := Verdict{
		Method:          "IST",
		Victim:          in.Victim,
		VictimSeqno:     in.VictimSeqno,
		VictimUUID:      in.VictimUUID,
		PositionValid:   in.PositionValid,
		SimulatedKill:   in.SimulatedKill,
		Donor:           d.Node,
		DonorNow:        d.LastCommitted,
		DonorOldest:     d.CachedDownto,
		SafetyThreshold: threshold,
		WindowSeqno:     window,
		GCache:          d.GCache,
	}

	if window > 0 {
		v.BytesPerSeqno = float64(d.GCache.EffectiveSizeBytes()) / float64(window)
	}
	v.HeadroomSeqno = in.VictimSeqno - threshold
	if hb := float64(in.VictimSeqno-d.CachedDownto) * v.BytesPerSeqno; hb > 0 {
		v.HeadroomBytes = int64(hb)
	}

	// Stage A — joiner position.
	if !in.PositionValid {
		v.Method = "SST"
		v.Reason = "조인 노드가 유효한 위치를 갖고 있지 않음 (seqno<0 또는 cluster UUID 불일치). " +
			"현재 startup.sh의 seqno:0 리셋도 여기에 해당 → gcache 크기와 무관하게 SST."
		return v
	}
	// Stage B — donor coverage.
	if in.VictimSeqno < threshold {
		v.Method = "SST"
		v.Reason = fmt.Sprintf("victim seqno %d < donor 안전임계 %d (gcache 최하단 %d). "+
			"Donor gcache에 누락 writeset이 없어 SST로 fallback.",
			in.VictimSeqno, threshold, d.CachedDownto)
		return v
	}
	v.Reason = fmt.Sprintf("victim seqno %d ≥ donor 안전임계 %d → 누락분이 gcache 안에 있어 IST 가능.",
		in.VictimSeqno, threshold)
	return v
}

// PredictKillNow answers "if I kill <victim> right now, will its rejoin be IST
// or SST?" using only live SQL reads (Phase 1, non-destructive). The victim
// must currently be up so we can read its committed position.
func (c *Client) PredictKillNow(ctx context.Context, victim, donor string) (Verdict, error) {
	if donor == "" {
		live, err := c.FirstLiveNode()
		if err != nil {
			return Verdict{}, err
		}
		if live == victim && len(c.prof.Nodes) > 1 {
			// pick a different live node as donor
			for _, n := range c.prof.Nodes {
				if n.Name != victim && n.Role != "garb" {
					if db, e := c.DB(n.Name); e == nil && db.Ping() == nil {
						live = n.Name
						break
					}
				}
			}
		}
		donor = live
	}
	if donor == victim {
		return Verdict{}, fmt.Errorf("donor and victim must differ; need at least 2 live SQL nodes")
	}

	donorSt := c.ReadStatus(ctx, donor)
	if !donorSt.Reachable {
		return Verdict{}, fmt.Errorf("donor %s unreachable: %s", donor, donorSt.Err)
	}
	victimSt := c.ReadStatus(ctx, victim)
	if !victimSt.Reachable {
		return Verdict{}, fmt.Errorf("victim %s unreachable (use grastate via SSH for a down node): %s",
			victim, victimSt.Err)
	}

	// Live victim → its position is valid and (being in the same cluster) its
	// uuid matches the donor's.
	uuidMatch := victimSt.ClusterStateUUID == "" ||
		victimSt.ClusterStateUUID == donorSt.ClusterStateUUID

	return Predict(PredictInput{
		Victim:        victim,
		VictimSeqno:   victimSt.LastCommitted,
		VictimUUID:    victimSt.ClusterStateUUID,
		PositionValid: victimSt.LastCommitted >= 0 && uuidMatch,
		SimulatedKill: true,
		Donor:         donorSt,
	}), nil
}
