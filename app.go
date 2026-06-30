package main

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"gcachelens/internal/galera"
	"gcachelens/internal/profile"
	"gcachelens/internal/results"
)

// App is the Wails root. Every exported method becomes callable from React.
type App struct {
	ctx      context.Context
	profiles *profile.Store
	results  *results.Store
	version  string

	mu      sync.Mutex
	clients map[string]*galera.Client // keyed by profileID
}

func NewApp() *App {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	store, err := profile.New(home)
	if err != nil {
		fmt.Println("profile store init failed:", err)
	}
	rstore, err := results.New(home)
	if err != nil {
		fmt.Println("results store init failed:", err)
	}
	return &App{profiles: store, results: rstore, clients: map[string]*galera.Client{}}
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	if a.version == "" {
		a.version = "dev"
	}
}

func (a *App) shutdown(ctx context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, c := range a.clients {
		c.Close()
		delete(a.clients, id)
	}
}

// clientFor returns a cached galera.Client for the profile, rebuilding it if the
// profile changed since last use.
func (a *App) clientFor(profileID string) (*galera.Client, error) {
	p, err := a.profiles.Get(profileID)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if c, ok := a.clients[profileID]; ok {
		// Rebuild if the profile was updated (cheap, connections are lazy).
		if c.Profile().UpdatedAt.Equal(p.UpdatedAt) {
			return c, nil
		}
		c.Close()
	}
	c := galera.NewClient(p)
	a.clients[profileID] = c
	return c, nil
}

// --- Profile management -------------------------------------------------

func (a *App) ListProfiles() ([]profile.Profile, error) { return a.profiles.List() }

func (a *App) SaveProfile(p profile.Profile) (profile.Profile, error) {
	saved, err := a.profiles.Save(p)
	if err != nil {
		return saved, err
	}
	a.mu.Lock()
	if c, ok := a.clients[saved.ID]; ok {
		c.Close()
		delete(a.clients, saved.ID)
	}
	a.mu.Unlock()
	return saved, nil
}

func (a *App) DeleteProfile(id string) error {
	a.mu.Lock()
	if c, ok := a.clients[id]; ok {
		c.Close()
		delete(a.clients, id)
	}
	a.mu.Unlock()
	return a.profiles.Delete(id)
}

func (a *App) ExportProfiles() (string, error) {
	b, err := a.profiles.Export()
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (a *App) ImportProfiles(jsonText string) (int, error) {
	return a.profiles.Import([]byte(jsonText))
}

func (a *App) ConfigDir() string {
	if a.profiles == nil {
		return ""
	}
	return a.profiles.Dir()
}

// --- Phase 1: read-only predictor / metrics -----------------------------

// ClusterStatus snapshots every node in the profile.
func (a *App) ClusterStatus(profileID string) ([]galera.NodeStatus, error) {
	c, err := a.clientFor(profileID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(a.ctx, 20*time.Second)
	defer cancel()
	p := c.Profile()
	out := make([]galera.NodeStatus, 0, len(p.Nodes))
	for _, n := range p.Nodes {
		if n.Role == "garb" {
			out = append(out, galera.NodeStatus{Node: n.Name, Err: "garb (arbitrator, no SQL)"})
			continue
		}
		out = append(out, c.ReadStatus(ctx, n.Name))
	}
	return out, nil
}

// SampleCluster reads the current seqno/byte counters from the first live node,
// for the continuous write-load monitor.
func (a *App) SampleCluster(profileID string) (galera.Sample, error) {
	c, err := a.clientFor(profileID)
	if err != nil {
		return galera.Sample{}, err
	}
	node, err := c.FirstLiveNode()
	if err != nil {
		return galera.Sample{}, err
	}
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
	defer cancel()
	return c.Sample(ctx, node)
}

// Predict answers "if I kill <victim> now, IST or SST?" (non-destructive).
func (a *App) Predict(profileID, victim, donor string) (galera.Verdict, error) {
	c, err := a.clientFor(profileID)
	if err != nil {
		return galera.Verdict{}, err
	}
	ctx, cancel := context.WithTimeout(a.ctx, 20*time.Second)
	defer cancel()
	return c.PredictKillNow(ctx, victim, donor)
}

// MeasureThroughput samples a node over windowMs and returns the write rate.
func (a *App) MeasureThroughput(profileID, node string, windowMs int) (galera.Throughput, error) {
	c, err := a.clientFor(profileID)
	if err != nil {
		return galera.Throughput{}, err
	}
	win := time.Duration(windowMs) * time.Millisecond
	ctx, cancel := context.WithTimeout(a.ctx, win+20*time.Second)
	defer cancel()
	return c.MeasureThroughput(ctx, node, win)
}

// --- Destructive test (SSH stop + live drift monitor, TestOnly) ---------

// KillNode stops the victim's mariadb over SSH and returns its frozen position.
// Destructive — the profile must be TestOnly.
func (a *App) KillNode(profileID, victim, donor string) (galera.KillResult, error) {
	c, err := a.clientFor(profileID)
	if err != nil {
		return galera.KillResult{}, err
	}
	ctx, cancel := context.WithTimeout(a.ctx, 60*time.Second)
	defer cancel()
	return c.KillNode(ctx, victim, donor)
}

// LiveGap reports how far the stopped victim has drifted from the donor's gcache
// (poll this on a ticker while load runs).
func (a *App) LiveGap(profileID, donor string, victimSeqno int64) (galera.Gap, error) {
	c, err := a.clientFor(profileID)
	if err != nil {
		return galera.Gap{}, err
	}
	ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
	defer cancel()
	return c.LiveGap(ctx, donor, victimSeqno)
}

// StartRecovery starts the victim again (it rejoins via IST or SST) and returns
// the error-log baseline line for PollRecovery. The frontend stamps the start
// time and polls PollRecovery once per second until Synced to time the rejoin.
func (a *App) StartRecovery(profileID, victim string) (int, error) {
	c, err := a.clientFor(profileID)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(a.ctx, 60*time.Second)
	defer cancel()
	return c.StartRecovery(ctx, victim)
}

// PollRecovery reports the rejoining victim's current state + detected method.
func (a *App) PollRecovery(profileID, victim string, baselineLine int) (galera.RecoveryStatus, error) {
	c, err := a.clientFor(profileID)
	if err != nil {
		return galera.RecoveryStatus{}, err
	}
	ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
	defer cancel()
	return c.PollRecovery(ctx, victim, baselineLine), nil
}

// ReadGrastate reads grastate.dat over SSH (frozen position of a down node).
func (a *App) ReadGrastate(profileID, node string) (galera.Grastate, error) {
	c, err := a.clientFor(profileID)
	if err != nil {
		return galera.Grastate{}, err
	}
	ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
	defer cancel()
	return c.ReadGrastate(ctx, node)
}

// StartSSTTest forces a full SST (wipe grastate.dat + galera.cache, then start)
// and returns the log baseline for PollRecovery. Destructive — TestOnly.
func (a *App) StartSSTTest(profileID, victim string) (int, error) {
	c, err := a.clientFor(profileID)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(a.ctx, 90*time.Second)
	defer cancel()
	return c.StartSSTTest(ctx, victim)
}

// DataDirSize returns the node's datadir size in bytes (du -sb) for SST-time
// prediction. Read-only.
func (a *App) DataDirSize(profileID, node string) (int64, error) {
	c, err := a.clientFor(profileID)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
	defer cancel()
	return c.DataDirSize(ctx, node)
}

// NICSpeed returns the link speed of victim's NIC on the path to peer (donor).
func (a *App) NICSpeed(profileID, node, peerNode string) (galera.NICInfo, error) {
	c, err := a.clientFor(profileID)
	if err != nil {
		return galera.NICInfo{}, err
	}
	peer, ok := c.Profile().NodeByName(peerNode)
	if !ok {
		return galera.NICInfo{}, fmt.Errorf("peer node %q not in profile", peerNode)
	}
	ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
	defer cancel()
	return c.NICSpeed(ctx, node, peer.Host)
}

// --- Results ------------------------------------------------------------

func (a *App) ListResults() ([]results.Result, error) { return a.results.List() }

func (a *App) SaveResult(r results.Result) (results.Result, error) { return a.results.Save(r) }

func (a *App) DeleteResult(id string) error { return a.results.Delete(id) }
