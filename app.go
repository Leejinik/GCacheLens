package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"gcachelens/internal/galera"
	"gcachelens/internal/profile"
	"gcachelens/internal/results"
	"gcachelens/internal/updater"

	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

// App is the Wails root. Every exported method becomes callable from React.
type App struct {
	ctx      context.Context
	profiles *profile.Store
	results  *results.Store
	version  string
	updater  *updater.Updater

	mu      sync.Mutex
	clients map[string]*galera.Client // keyed by profileID

	installing atomic.Bool // single-flight guard for installUpdate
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
	home, _ := os.UserHomeDir()
	cfgDir := filepath.Join(home, ".gcachelens")
	a.updater = updater.New(updater.Config{
		Owner:          "Leejinik",
		Repo:           "GCacheLens",
		AssetName:      releaseAssetName(),
		CurrentVersion: a.version,
		ConfigDir:      cfgDir,
	})
	if exe, err := os.Executable(); err == nil {
		a.updater.CleanupLeftovers(exe)
	}
}

// releaseAssetName is the GitHub Release asset this build should look for. It
// must match the filenames produced by .github/workflows/release.yml character
// for character: when the GitHub API is rate-limited the updater falls back to
// assembling the download URL from this name (see internal/updater/updater.go).
func releaseAssetName() string {
	switch runtime.GOOS {
	case "linux":
		// e.g. GCacheLens-linux-amd64. GOARCH keeps this honest if an arm64
		// job is ever added to the workflow.
		return "GCacheLens-linux-" + runtime.GOARCH
	case "darwin":
		// One universal .app (Intel + Apple Silicon), zipped by the macOS job.
		return "GCacheLens-macos-universal.zip"
	default:
		return "GCacheLens.exe"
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

// --- Auto-update --------------------------------------------------------

// GetCurrentVersion returns the build-time version (or "dev" for local builds).
func (a *App) GetCurrentVersion() string {
	if a.updater == nil {
		return a.version
	}
	return a.updater.CurrentVersion()
}

// CheckForUpdate queries GitHub Releases for a newer build. Pure check — it
// does NOT record an auto-apply attempt.
func (a *App) CheckForUpdate() (updater.UpdateInfo, error) {
	if a.updater == nil {
		return updater.UpdateInfo{CurrentVersion: a.version}, nil
	}
	return a.updater.Check(a.ctx)
}

// UpdateInstallSupported tells the frontend whether "update now" installs in
// the app (Windows) or only opens the release page (Linux, macOS).
func (a *App) UpdateInstallSupported() bool { return updater.InstallSupported() }

// ApplyUpdate is the manual "update now" button. It installs the new version
// the same way the startup path does (download to %TEMP%, verify, hand off to
// the new exe, quit). If the in-app install cannot start, it falls back to
// opening the release page in the browser and returns the reason.
func (a *App) ApplyUpdate(info updater.UpdateInfo) error {
	if a.updater == nil {
		return errors.New("updater not initialised")
	}
	if updater.InstallSupported() {
		err := a.installUpdate(info)
		if err == nil {
			return nil
		}
		a.openReleasePage(info)
		return fmt.Errorf("자동 설치 실패, 다운로드 페이지를 엽니다: %w", err)
	}
	a.openReleasePage(info)
	return nil
}

func (a *App) openReleasePage(info updater.UpdateInfo) {
	url := "https://github.com/Leejinik/GCacheLens/releases/latest"
	if info.LatestVersion != "" {
		url = fmt.Sprintf("https://github.com/Leejinik/GCacheLens/releases/tag/%s", info.LatestVersion)
	}
	wailsruntime.BrowserOpenURL(a.ctx, url)
}

// installUpdate stages and verifies the new exe, starts it in install mode,
// and quits this app once the installer confirms it is alive. Single-flight:
// a second call while one is running returns an error.
func (a *App) installUpdate(info updater.UpdateInfo) error {
	if !a.installing.CompareAndSwap(false, true) {
		return errors.New("이미 업데이트를 설치하는 중입니다")
	}
	a.updater.Logf("install %s → %s: download %s", a.version, info.LatestVersion, info.DownloadURL)
	staged, err := a.updater.Stage(a.ctx, info)
	if err != nil {
		a.installing.Store(false)
		a.updater.Logf("install aborted (download/verify): %v", err)
		return err
	}
	inst, err := a.updater.Launch(staged, info)
	if err != nil {
		a.installing.Store(false)
		a.updater.Logf("install aborted (launch): %v", err)
		return err
	}
	a.updater.Logf("installer is running; quitting %s", a.version)
	go func() {
		time.Sleep(1500 * time.Millisecond) // let the frontend show "installing…"
		// If the installer died meanwhile (killed by an antivirus) or gave up
		// (this app was frozen past its 30 s wait), nobody would start an app
		// after we quit. Stay open; the manual badge comes back.
		if !inst.Alive() {
			a.updater.Logf("installer is gone before quitting; staying on %s", a.version)
			a.installing.Store(false)
			wailsruntime.EventsEmit(a.ctx, "update:cancelled")
			return
		}
		wailsruntime.Quit(a.ctx)
	}()
	// The installer waits 30 s for this process to exit. If we are still alive
	// after 45 s, quitting was blocked (e.g. a "discard unsaved changes?" prompt)
	// and the installer gave up without changing anything: allow another try.
	time.AfterFunc(45*time.Second, func() {
		a.updater.Logf("still running 45 s after handing off; install did not happen")
		a.installing.Store(false)
	})
	return nil
}

// GetPendingReleaseNotes returns release notes stashed by the previous version
// right before it triggered the update, iff they belong to the current binary
// version. Returns nil when there's nothing to show.
func (a *App) GetPendingReleaseNotes() *updater.PendingNotes {
	if a.updater == nil {
		return nil
	}
	notes, ok, _ := a.updater.LoadPendingNotes()
	if !ok {
		return nil
	}
	return &notes
}

// MarkReleaseNotesSeen deletes the stashed notes file so it won't pop again.
func (a *App) MarkReleaseNotesSeen() error {
	if a.updater == nil {
		return nil
	}
	return a.updater.ClearPendingNotes()
}

// AutoUpdate is the startup update check. If a newer release exists it installs
// it (Applying=true, the app quits shortly and the new version starts). It
// falls back to the manual badge (Blocked=true) when installing is not
// supported, when this run follows a failed install (--skip-update), when the
// same target already failed maxAutoTries times, or when staging fails.
func (a *App) AutoUpdate() updater.AutoUpdateResult {
	if a.updater == nil {
		return updater.AutoUpdateResult{}
	}
	if updater.StartedByUpdate() {
		a.updater.Logf("started by update as %s", a.version)
	}
	info, err := a.updater.Check(a.ctx)
	if err != nil {
		a.updater.Logf("check failed: %v", err)
		return updater.AutoUpdateResult{Info: info}
	}
	if !info.Available {
		return updater.AutoUpdateResult{Info: info}
	}
	block := func(reason string) updater.AutoUpdateResult {
		a.updater.Logf("auto-update %s → %s not applied: %s", a.version, info.LatestVersion, reason)
		return updater.AutoUpdateResult{Blocked: true, Reason: reason, Info: info}
	}
	switch {
	case !updater.InstallSupported():
		return block("이 OS에서는 자동 설치를 지원하지 않습니다")
	case updater.SkipUpdateRequested():
		return block("직전 설치가 실패해 이번 실행에서는 자동 설치를 건너뜁니다")
	case !a.updater.ShouldAutoApply(info):
		return block("이 버전 자동 설치가 여러 번 실패해 멈췄습니다")
	}
	if err := a.installUpdate(info); err != nil {
		return block(err.Error())
	}
	return updater.AutoUpdateResult{Applying: true, Info: info}
}
