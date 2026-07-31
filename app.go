package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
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

// ApplyUpdate no longer self-replaces the running binary. It opens the GitHub
// release page for the new version in the default browser so the user can
// download the new exe and drop it in manually.
//
// Why: rewriting our own on-disk image and relaunching it is a textbook malware
// heuristic. The corporate EDR quarantines self-updating executables, which
// left the app with no runnable binary in the field. A manual download to a
// fresh path sidesteps the whole self-modification trip.
func (a *App) ApplyUpdate(info updater.UpdateInfo) error {
	if a.updater == nil {
		return errors.New("updater not initialised")
	}
	url := "https://github.com/Leejinik/GCacheLens/releases/latest"
	if info.LatestVersion != "" {
		url = fmt.Sprintf("https://github.com/Leejinik/GCacheLens/releases/tag/%s", info.LatestVersion)
	}
	wailsruntime.BrowserOpenURL(a.ctx, url)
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

// ShowUpdateModeNoticeOnce shows a one-time native notice explaining that the
// in-app auto-update switched from silent self-replacement to "notify + manual
// download", because the corporate EDR security policy quarantines self-
// replacing executables (in the field it left the app with no runnable binary).
// It fires at most once per install, guarded by a marker file in the config dir.
func (a *App) ShowUpdateModeNoticeOnce() {
	// Windows-only: the notice explains why the self-replacing updater was
	// dropped, and the corporate EDR product it refers to only runs on Windows.
	// Other platforms never had a self-replacing updater in the first place (see
	// internal/updater/apply_other.go), so there is nothing to explain.
	if runtime.GOOS != "windows" {
		return
	}
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".gcachelens")
	marker := filepath.Join(dir, "update-mode-notice.seen")
	if _, err := os.Stat(marker); err == nil {
		return // already shown on this install
	}
	_, _ = wailsruntime.MessageDialog(a.ctx, wailsruntime.MessageDialogOptions{
		Type:  wailsruntime.InfoDialog,
		Title: "자동 업데이트 방식 변경 안내",
		Message: "사내 EDR 보안 정책이 자기교체식 자동 업데이트를 차단하여, 앞으로는 새 버전이 " +
			"나오면 자동 설치 대신 ‘알림 + 수동 다운로드’ 방식으로 동작합니다.\n\n" +
			"새 버전이 있으면 화면에 다운로드 안내가 표시되고, 클릭하면 릴리스 페이지가 브라우저로 열립니다.",
	})
	_ = os.MkdirAll(dir, 0755)
	_ = os.WriteFile(marker, []byte("seen"), 0644)
}

// AutoUpdate is the startup update check. It is NOTIFY-ONLY: it asks GitHub for
// a newer build and, if one exists, reports it (Blocked=true) so the frontend
// shows a manual "download" pill. It never self-replaces or quits.
//
// 자기교체(자기 이미지 교체 + 재실행)는 사내 EDR가 악성으로 판정해 격리하므로
// 제거했다. 새 버전 감지 시 알림만 하고, 실제 다운로드는 ApplyUpdate가 릴리스
// 페이지를 브라우저로 열어 사용자가 수동으로 받도록 한다.
func (a *App) AutoUpdate() updater.AutoUpdateResult {
	if a.updater == nil {
		return updater.AutoUpdateResult{}
	}
	info, err := a.updater.Check(a.ctx)
	if err != nil || !info.Available {
		return updater.AutoUpdateResult{Info: info}
	}
	// Available → surface the manual-download pill (Blocked repurposed as
	// "notify, do not auto-apply").
	return updater.AutoUpdateResult{Blocked: true, Info: info}
}
