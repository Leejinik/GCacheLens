// Package results persists named recovery-test results to
// ~/.gcachelens/results.json (shared dir with profiles).
package results

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Result is one recorded IST/SST recovery measurement.
type Result struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	ProfileName     string    `json:"profileName"`
	Victim          string    `json:"victim"`
	Donor           string    `json:"donor"`
	Method          string    `json:"method"`          // IST | SST | unknown — what ACTUALLY ran
	PredictedMethod string    `json:"predictedMethod"` // IST | SST — what the test intended/expected
	Forced          string    `json:"forced"`          // "" | "sst" (grastate wiped to force SST)
	GapSeqno        int64     `json:"gapSeqno"`        // drift at recovery (IST); 0 for forced SST
	GapBytes        int64     `json:"gapBytes"`        // drift in bytes (x-axis of the chart)
	GcacheBytes     int64     `json:"gcacheBytes"`     // donor gcache effective size
	Seconds         float64   `json:"seconds"`         // wall-clock to Synced (y-axis)
	Evidence        string    `json:"evidence"`
	CreatedAt       time.Time `json:"createdAt"`

	// SST transfer detail (0 when not measured).
	ReceivedBytes int64   `json:"receivedBytes"` // datadir growth during transfer
	DataDirBytes  int64   `json:"dataDirBytes"`  // final datadir size
	AvgMBps       float64 `json:"avgMBps"`       // measured average inflow
	PeakMBps      float64 `json:"peakMBps"`      // measured peak inflow
	NicMbit       int     `json:"nicMbit"`       // NIC link speed (Mb/s)
	Iface         string  `json:"iface"`
}

type fileLayout struct {
	Version int      `json:"version"`
	Results []Result `json:"results"`
}

const fileVersion = 1

type Store struct {
	path string
	mu   sync.RWMutex
}

// New returns a Store in the shared ~/.gcachelens dir.
func New(homeDir string) (*Store, error) {
	dir := filepath.Join(homeDir, ".gcachelens")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create config dir: %w", err)
	}
	return &Store{path: filepath.Join(dir, "results.json")}, nil
}

func (s *Store) loadLocked() (fileLayout, error) {
	var layout fileLayout
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) || (err == nil && len(b) == 0) {
		return fileLayout{Version: fileVersion, Results: []Result{}}, nil
	}
	if err != nil {
		return layout, err
	}
	if err := json.Unmarshal(b, &layout); err != nil {
		return layout, fmt.Errorf("parse results.json: %w", err)
	}
	if layout.Results == nil {
		layout.Results = []Result{}
	}
	return layout, nil
}

func (s *Store) saveLocked(layout fileLayout) error {
	layout.Version = fileVersion
	b, err := json.MarshalIndent(layout, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// List returns all results, newest first.
func (s *Store) List() ([]Result, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	layout, err := s.loadLocked()
	if err != nil {
		return nil, err
	}
	sort.Slice(layout.Results, func(i, j int) bool {
		return layout.Results[i].CreatedAt.After(layout.Results[j].CreatedAt)
	})
	return layout.Results, nil
}

// Save appends a new result (assigns ID + CreatedAt).
func (s *Store) Save(r Result) (Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Name == "" {
		return Result{}, errors.New("name is required")
	}
	layout, err := s.loadLocked()
	if err != nil {
		return Result{}, err
	}
	if r.ID == "" {
		r.ID = uuid.NewString()
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now()
	}
	layout.Results = append(layout.Results, r)
	if err := s.saveLocked(layout); err != nil {
		return Result{}, err
	}
	return r, nil
}

// Delete removes a result by id.
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	layout, err := s.loadLocked()
	if err != nil {
		return err
	}
	out := layout.Results[:0]
	found := false
	for _, r := range layout.Results {
		if r.ID == id {
			found = true
			continue
		}
		out = append(out, r)
	}
	if !found {
		return fmt.Errorf("result %s not found", id)
	}
	layout.Results = out
	return s.saveLocked(layout)
}

// Export returns the raw JSON for sharing.
func (s *Store) Export() ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	layout, err := s.loadLocked()
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(layout, "", "  ")
}
