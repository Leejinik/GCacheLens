// Package profile persists Galera cluster connection profiles to
// ~/.galera-tester/profiles.json. Adapted from the kafka-client profile store.
package profile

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

// Node is a single MariaDB/Galera member of the cluster.
type Node struct {
	Name      string `json:"name"`      // logical name, e.g. "db_1"
	Host      string `json:"host"`      // IP or hostname reachable from this machine
	MySQLPort int    `json:"mysqlPort"` // default 3306
	SSHPort   int    `json:"sshPort"`   // default 22
	Role      string `json:"role"`      // "primary" | "secondary" | "garb"
}

// MySQLAuth is the account used to read wsrep_* status and (Phase 2) drive load.
type MySQLAuth struct {
	User     string `json:"user"`
	Password string `json:"password"`
}

// SSHAuth is the account used for systemctl/log/grastate access (Phase 2).
// Either KeyPath or Password may be set; KeyPath takes precedence.
type SSHAuth struct {
	User     string `json:"user"`
	KeyPath  string `json:"keyPath,omitempty"`
	Password string `json:"password,omitempty"`
}

// Profile is a saved Galera cluster the tool can target.
type Profile struct {
	ID    string    `json:"id"`
	Name  string    `json:"name"`
	Nodes []Node    `json:"nodes"`
	MySQL MySQLAuth `json:"mysql"`
	SSH   SSHAuth   `json:"ssh"`

	// DataDir holds grastate.dat and galera.cache (default /data/mariadb-data).
	DataDir string `json:"dataDir"`
	// ErrorLog is the mariadbd error log used to detect IST/SST
	// (default /data/mariadb-log/mariadb.err).
	ErrorLog string `json:"errorLog"`

	// TestOnly must be true to permit Phase 2 destructive actions
	// (node stop/start, load). A safety gate against running against prod.
	TestOnly bool `json:"testOnly"`

	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// NodeByName returns the node with the given logical name.
func (p Profile) NodeByName(name string) (Node, bool) {
	for _, n := range p.Nodes {
		if n.Name == name {
			return n, true
		}
	}
	return Node{}, false
}

type fileLayout struct {
	Version  int       `json:"version"`
	Profiles []Profile `json:"profiles"`
}

const fileVersion = 1

// Store persists profiles to ~/.galera-tester/profiles.json.
type Store struct {
	dir  string
	path string
	mu   sync.RWMutex
}

// New returns a Store rooted at the given home directory.
func New(homeDir string) (*Store, error) {
	dir := filepath.Join(homeDir, ".galera-tester")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create config dir: %w", err)
	}
	return &Store{dir: dir, path: filepath.Join(dir, "profiles.json")}, nil
}

// Dir returns the config directory.
func (s *Store) Dir() string { return s.dir }

func (s *Store) loadLocked() (fileLayout, error) {
	var layout fileLayout
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) || (err == nil && len(b) == 0) {
		return fileLayout{Version: fileVersion, Profiles: []Profile{}}, nil
	}
	if err != nil {
		return layout, err
	}
	if err := json.Unmarshal(b, &layout); err != nil {
		return layout, fmt.Errorf("parse profiles.json: %w", err)
	}
	if layout.Profiles == nil {
		layout.Profiles = []Profile{}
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

// List returns all profiles, sorted by name.
func (s *Store) List() ([]Profile, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	layout, err := s.loadLocked()
	if err != nil {
		return nil, err
	}
	sort.Slice(layout.Profiles, func(i, j int) bool {
		return layout.Profiles[i].Name < layout.Profiles[j].Name
	})
	return layout.Profiles, nil
}

// Get returns a single profile by id.
func (s *Store) Get(id string) (Profile, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	layout, err := s.loadLocked()
	if err != nil {
		return Profile{}, err
	}
	for _, p := range layout.Profiles {
		if p.ID == id {
			return p, nil
		}
	}
	return Profile{}, fmt.Errorf("profile %s not found", id)
}

// GetByName returns a single profile by its display name (handy for the CLI).
func (s *Store) GetByName(name string) (Profile, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	layout, err := s.loadLocked()
	if err != nil {
		return Profile{}, err
	}
	for _, p := range layout.Profiles {
		if p.Name == name {
			return p, nil
		}
	}
	return Profile{}, fmt.Errorf("profile %q not found", name)
}

func validate(p Profile) error {
	if p.Name == "" {
		return errors.New("name is required")
	}
	if len(p.Nodes) == 0 {
		return errors.New("at least one node is required")
	}
	return nil
}

// applyDefaults fills in conventional ports/paths so callers can omit them.
func applyDefaults(p *Profile) {
	for i := range p.Nodes {
		if p.Nodes[i].MySQLPort == 0 {
			p.Nodes[i].MySQLPort = 3306
		}
		if p.Nodes[i].SSHPort == 0 {
			p.Nodes[i].SSHPort = 22
		}
	}
	if p.DataDir == "" {
		p.DataDir = "/data/mariadb-data"
	}
	if p.ErrorLog == "" {
		p.ErrorLog = "/data/mariadb-log/mariadb.err"
	}
}

// Save creates or updates a profile. If p.ID is empty a new ID is assigned.
func (s *Store) Save(p Profile) (Profile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := validate(p); err != nil {
		return Profile{}, err
	}
	applyDefaults(&p)
	layout, err := s.loadLocked()
	if err != nil {
		return Profile{}, err
	}
	now := time.Now()
	if p.ID == "" {
		p.ID = uuid.NewString()
		p.CreatedAt = now
		p.UpdatedAt = now
		layout.Profiles = append(layout.Profiles, p)
	} else {
		found := false
		for i, existing := range layout.Profiles {
			if existing.ID == p.ID {
				p.CreatedAt = existing.CreatedAt
				p.UpdatedAt = now
				layout.Profiles[i] = p
				found = true
				break
			}
		}
		if !found {
			return Profile{}, fmt.Errorf("profile %s not found", p.ID)
		}
	}
	if err := s.saveLocked(layout); err != nil {
		return Profile{}, err
	}
	return p, nil
}

// Delete removes a profile by id.
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	layout, err := s.loadLocked()
	if err != nil {
		return err
	}
	out := layout.Profiles[:0]
	deleted := false
	for _, p := range layout.Profiles {
		if p.ID == id {
			deleted = true
			continue
		}
		out = append(out, p)
	}
	if !deleted {
		return fmt.Errorf("profile %s not found", id)
	}
	layout.Profiles = out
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

// Import merges profiles from JSON; existing ids are overwritten.
func (s *Store) Import(data []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var incoming fileLayout
	if err := json.Unmarshal(data, &incoming); err != nil {
		return 0, fmt.Errorf("invalid import payload: %w", err)
	}
	current, err := s.loadLocked()
	if err != nil {
		return 0, err
	}
	index := make(map[string]int, len(current.Profiles))
	for i, p := range current.Profiles {
		index[p.ID] = i
	}
	added := 0
	now := time.Now()
	for _, p := range incoming.Profiles {
		if validate(p) != nil {
			continue
		}
		applyDefaults(&p)
		if p.ID == "" {
			p.ID = uuid.NewString()
		}
		if p.CreatedAt.IsZero() {
			p.CreatedAt = now
		}
		p.UpdatedAt = now
		if idx, ok := index[p.ID]; ok {
			current.Profiles[idx] = p
		} else {
			current.Profiles = append(current.Profiles, p)
			index[p.ID] = len(current.Profiles) - 1
		}
		added++
	}
	if err := s.saveLocked(current); err != nil {
		return 0, err
	}
	return added, nil
}
