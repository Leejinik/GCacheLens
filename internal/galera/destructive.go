package galera

import (
	"context"
	"fmt"
	"time"
)

// KillResult is returned after a victim is stopped. The frontend then polls
// LiveGap(donor, VictimSeqno) to watch the node drift out of the gcache.
type KillResult struct {
	Victim      string    `json:"victim"`
	Donor       string    `json:"donor"`
	VictimSeqno int64     `json:"victimSeqno"` // frozen committed position at kill
	VictimUUID  string    `json:"victimUuid"`
	StoppedAt   time.Time `json:"stoppedAt"`
	AlreadyDown bool      `json:"alreadyDown"` // true → was already stopped; position read from grastate
	Source      string    `json:"source"`      // "sql" | "grastate" | "galera_recovery"
}

// KillNode prepares a victim for drift monitoring:
//   - if it is up → capture its committed position via SQL, then clean-stop it
//     (seqno + galera.cache preserved so a later rejoin can IST)
//   - if it is already down → read the frozen position from grastate.dat over
//     SSH (falling back to galera_recovery when seqno is -1)
//
// Destructive — requires a TestOnly profile.
func (c *Client) KillNode(ctx context.Context, victim, donor string) (KillResult, error) {
	if err := c.requireTestOnly(); err != nil {
		return KillResult{}, err
	}
	donor, err := c.resolveDonor(victim, donor)
	if err != nil {
		return KillResult{}, err
	}
	if dSt := c.ReadStatus(ctx, donor); !dSt.Reachable {
		return KillResult{}, fmt.Errorf("donor %s 에 접속할 수 없습니다: %s", donor, dSt.Err)
	}

	res := KillResult{Victim: victim, Donor: donor, StoppedAt: time.Now()}

	vSt := c.ReadStatus(ctx, victim)
	if vSt.Reachable {
		// Up → capture position, then stop.
		res.VictimSeqno = vSt.LastCommitted
		res.VictimUUID = vSt.ClusterStateUUID
		res.Source = "sql"
		if err := c.StopVictim(ctx, victim, ModeIST); err != nil {
			return KillResult{}, err
		}
		return res, nil
	}

	// Already down → recover the frozen position from grastate over SSH.
	res.AlreadyDown = true
	g, gErr := c.ReadGrastate(ctx, victim)
	if gErr != nil {
		return KillResult{}, fmt.Errorf("victim %s 가 SQL 미응답이고 grastate.dat 도 읽지 못했습니다 (SSH 확인): %v", victim, gErr)
	}
	res.VictimUUID = g.UUID
	res.VictimSeqno = g.Seqno
	res.Source = "grastate"
	if res.VictimSeqno < 0 {
		// crash shutdown leaves seqno -1 → recover from InnoDB.
		if seq, rErr := c.GaleraRecover(ctx, victim); rErr == nil && seq >= 0 {
			res.VictimSeqno = seq
			res.Source = "galera_recovery"
		}
	}
	if res.VictimSeqno < 0 {
		return KillResult{}, fmt.Errorf("victim %s 의 frozen seqno 를 확인할 수 없습니다 (grastate seqno=-1, galera_recovery 실패)", victim)
	}
	return res, nil
}

// StartSSTTest forces a full SST on the victim: stop mariadb (if up), delete
// grastate.dat and galera.cache so the node has no saved position, capture the
// error-log baseline, then start. Returns the baseline line for PollRecovery.
// Destructive — requires TestOnly.
func (c *Client) StartSSTTest(ctx context.Context, victim string) (int, error) {
	if err := c.requireTestOnly(); err != nil {
		return 0, err
	}
	// Stop (best-effort; systemctl stop on an already-stopped unit returns 0).
	if _, err := c.runSSH(ctx, victim, "systemctl stop mariadb"); err != nil {
		return 0, fmt.Errorf("stop mariadb: %w", err)
	}
	dd := c.prof.DataDir
	if _, err := c.runSSH(ctx, victim, "rm -f "+dd+"/grastate.dat "+dd+"/galera.cache"); err != nil {
		return 0, fmt.Errorf("grastate.dat/galera.cache 삭제 실패: %w", err)
	}
	baseline, _ := c.errorLogLineCount(ctx, victim)
	if err := c.StartVictim(ctx, victim); err != nil {
		return baseline, err
	}
	return baseline, nil
}

// resolveDonor returns donor as-is (validated) or auto-picks a live SQL node
// other than the victim.
func (c *Client) resolveDonor(victim, donor string) (string, error) {
	if donor != "" {
		if donor == victim {
			return "", fmt.Errorf("donor 와 victim 은 달라야 합니다")
		}
		return donor, nil
	}
	for _, n := range c.prof.Nodes {
		if n.Name == victim || n.Role == "garb" {
			continue
		}
		if db, e := c.DB(n.Name); e == nil && db.Ping() == nil {
			return n.Name, nil
		}
	}
	return "", fmt.Errorf("victim 외에 살아있는 데이터 노드(donor)가 없습니다")
}

// Gap is the live distance of a frozen victim position from the donor head —
// the core of the destructive-test live monitor.
type Gap struct {
	Donor       string `json:"donor"`
	DonorNow    int64  `json:"donorNow"`    // S_now
	DonorOldest int64  `json:"donorOldest"` // S_oldest (cached_downto)
	VictimSeqno int64  `json:"victimSeqno"` // frozen position

	GapSeqno        int64 `json:"gapSeqno"`        // DonorNow - VictimSeqno (writesets piled up since kill)
	SafetyThreshold int64 `json:"safetyThreshold"` // below this → SST
	WouldSST        bool  `json:"wouldSst"`        // VictimSeqno < threshold now

	BytesPerSeqno float64 `json:"bytesPerSeqno"`
	HeadroomBytes int64   `json:"headroomBytes"` // bytes left before SST
	HeadroomSeqno int64   `json:"headroomSeqno"` // VictimSeqno - threshold
}

// LiveGap computes the current gap of a fixed victim seqno against the donor.
// Call repeatedly (e.g. on a ticker) while load runs, to watch the victim
// approach / cross the IST threshold.
func (c *Client) LiveGap(ctx context.Context, donor string, victimSeqno int64) (Gap, error) {
	st := c.ReadStatus(ctx, donor)
	if !st.Reachable {
		return Gap{}, fmt.Errorf("donor %s 에 접속할 수 없습니다: %s", donor, st.Err)
	}
	v := Predict(PredictInput{Donor: st, VictimSeqno: victimSeqno, PositionValid: true})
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
