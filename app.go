package main

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"galera-tester/internal/galera"
	"galera-tester/internal/profile"
)

// App is the Wails root. Every exported method becomes callable from React.
type App struct {
	ctx      context.Context
	profiles *profile.Store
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
	return &App{profiles: store, clients: map[string]*galera.Client{}}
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

// BeginOp captures a baseline before the operator performs a real operation.
func (a *App) BeginOp(profileID, node string) (galera.Sample, error) {
	c, err := a.clientFor(profileID)
	if err != nil {
		return galera.Sample{}, err
	}
	ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
	defer cancel()
	return c.BeginOp(ctx, node)
}

// EndOp captures the delta after the operator finishes. `begin` is the value
// returned from BeginOp, round-tripped through the frontend.
func (a *App) EndOp(profileID, node string, begin galera.Sample, label string, count int) (galera.OpCost, error) {
	c, err := a.clientFor(profileID)
	if err != nil {
		return galera.OpCost{}, err
	}
	ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
	defer cancel()
	return c.EndOp(ctx, node, begin, label, count)
}

// --- Phase 2: benchmark harness (destructive, TestOnly) -----------------

// ReadGrastate reads grastate.dat over SSH (for a down node's frozen position).
func (a *App) ReadGrastate(profileID, node string) (galera.Grastate, error) {
	c, err := a.clientFor(profileID)
	if err != nil {
		return galera.Grastate{}, err
	}
	ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
	defer cancel()
	return c.ReadGrastate(ctx, node)
}

// LiveGap reports the current distance of a frozen victim seqno from the donor
// head — used to watch a stopped node approach the IST threshold.
func (a *App) LiveGap(profileID, donor string, victimSeqno int64) (galera.Gap, error) {
	c, err := a.clientFor(profileID)
	if err != nil {
		return galera.Gap{}, err
	}
	ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
	defer cancel()
	return c.LiveGap(ctx, donor, victimSeqno)
}

// RunBenchTrial performs one kill→(grow gap)→rejoin→measure trial. Destructive;
// the profile must be TestOnly. Long-running — give it a generous frontend wait.
func (a *App) RunBenchTrial(profileID, victim, donor, mode string, targetGap int64, growTimeoutSec, recoverTimeoutSec int) (galera.BenchResult, error) {
	c, err := a.clientFor(profileID)
	if err != nil {
		return galera.BenchResult{}, err
	}
	o := galera.TrialOptions{
		Victim:         victim,
		Donor:          donor,
		Mode:           galera.RejoinMode(mode),
		TargetGapSeqno: targetGap,
		GrowTimeout:    time.Duration(growTimeoutSec) * time.Second,
		RecoverTimeout: time.Duration(recoverTimeoutSec) * time.Second,
	}
	// No outer timeout: a trial may legitimately take hours (large SST).
	return c.RunTrial(a.ctx, o)
}

// RecommendGCache sizes gcache from a measured write rate and a target outage.
func (a *App) RecommendGCache(bytesPerHour, targetHours, marginFactor float64) galera.GCacheRecommendation {
	return galera.RecommendGCache(bytesPerHour, targetHours, marginFactor)
}
