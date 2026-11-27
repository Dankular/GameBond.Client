package gatewaycfg

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const (
	// HistoryLimit is the number of history documents kept.
	HistoryLimit = 100
	// AuditMaxBytes is the size at which gw/audit.jsonl rotates to audit.jsonl.1.
	AuditMaxBytes = 5 << 20
)

// HistoryMeta is the metadata of one history entry as shown in state.json.
type HistoryMeta struct {
	Revision int64  `json:"revision"`
	At       int64  `json:"at"`
	Actor    string `json:"actor"`
	Note     string `json:"note"`
	State    string `json:"state"` // confirmed|reverted|pending|failed
}

// HistoryDoc is gw/history/<revision>.json.
type HistoryDoc struct {
	HistoryMeta
	Config *Config `json:"config"`
}

// PendingFile is gw/pending.json: the configuration applied but not yet confirmed.
type PendingFile struct {
	Config           *Config `json:"config"`
	Actor            string  `json:"actor"`
	Note             string  `json:"note"`
	AppliedAt        int64   `json:"applied_at"`
	ConfirmDeadline  int64   `json:"confirm_deadline"` // unix seconds, 0 = none
	TimeoutSeconds   int     `json:"timeout_seconds"`
	PreviousRevision int64   `json:"previous_revision"`
}

// AuditEntry is one line of gw/audit.jsonl.
type AuditEntry struct {
	At          int64  `json:"at"`
	Actor       string `json:"actor"`
	Action      string `json:"action"`
	Revision    int64  `json:"revision"`
	OK          bool   `json:"ok"`
	Error       string `json:"error,omitempty"`
	DiffSummary string `json:"diff_summary,omitempty"`
}

// Store persists the gateway configuration under one directory (<runtime>/gw).
type Store struct {
	dir string
	mu  sync.Mutex // audit appends and history pruning
}

// NewStore creates the directory tree.
func NewStore(dir string) (*Store, error) {
	s := &Store{dir: dir}
	for _, d := range []string{dir, s.historyDir()} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Store) Dir() string         { return s.dir }
func (s *Store) configPath() string  { return filepath.Join(s.dir, "config.json") }
func (s *Store) pendingPath() string { return filepath.Join(s.dir, "pending.json") }
func (s *Store) historyDir() string  { return filepath.Join(s.dir, "history") }
func (s *Store) auditPath() string   { return filepath.Join(s.dir, "audit.jsonl") }
func (s *Store) historyPath(rev int64) string {
	return filepath.Join(s.historyDir(), strconv.FormatInt(rev, 10)+".json")
}

// writeFileAtomic writes data to a temp file in the same directory, syncs it and renames it over path.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

func writeJSONAtomic(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, b)
}

func readJSON(path string, v any) (bool, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return true, fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	return true, nil
}

// LoadConfig returns the last confirmed document, or nil when none was ever confirmed.
func (s *Store) LoadConfig() (*Config, error) {
	var c Config
	ok, err := readJSON(s.configPath(), &c)
	if !ok || err != nil {
		return nil, err
	}
	return &c, nil
}

func (s *Store) SaveConfig(c *Config) error { return writeJSONAtomic(s.configPath(), c) }

// LoadPending returns the unconfirmed record, or nil.
func (s *Store) LoadPending() (*PendingFile, error) {
	var p PendingFile
	ok, err := readJSON(s.pendingPath(), &p)
	if !ok || err != nil {
		return nil, err
	}
	return &p, nil
}

func (s *Store) SavePending(p *PendingFile) error { return writeJSONAtomic(s.pendingPath(), p) }

func (s *Store) ClearPending() error {
	err := os.Remove(s.pendingPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// SaveHistory writes (or rewrites) the history document for a revision and prunes to HistoryLimit.
func (s *Store) SaveHistory(d *HistoryDoc) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := writeJSONAtomic(s.historyPath(d.Revision), d); err != nil {
		return err
	}
	revs := s.historyRevisionsLocked()
	for len(revs) > HistoryLimit {
		os.Remove(s.historyPath(revs[0]))
		revs = revs[1:]
	}
	return nil
}

// LoadHistory returns one stored document.
func (s *Store) LoadHistory(rev int64) (*HistoryDoc, error) {
	var d HistoryDoc
	ok, err := readJSON(s.historyPath(rev), &d)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("revision %d: %w", rev, os.ErrNotExist)
	}
	return &d, nil
}

// historyRevisionsLocked lists stored revisions ascending.
func (s *Store) historyRevisionsLocked() []int64 {
	ents, _ := os.ReadDir(s.historyDir())
	var revs []int64
	for _, e := range ents {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		if n, err := strconv.ParseInt(name, 10, 64); err == nil && n >= 0 {
			revs = append(revs, n)
		}
	}
	sort.Slice(revs, func(i, j int) bool { return revs[i] < revs[j] })
	return revs
}

// ListHistory returns the metadata of all stored documents, newest first.
func (s *Store) ListHistory() []HistoryMeta {
	s.mu.Lock()
	revs := s.historyRevisionsLocked()
	s.mu.Unlock()
	out := make([]HistoryMeta, 0, len(revs))
	for i := len(revs) - 1; i >= 0; i-- {
		d, err := s.LoadHistory(revs[i])
		if err != nil {
			continue
		}
		out = append(out, d.HistoryMeta)
	}
	return out
}

// MaxRevision is the highest revision known on disk (config, pending, history).
func (s *Store) MaxRevision() int64 {
	var max int64
	if c, _ := s.LoadConfig(); c != nil {
		max = c.Revision
	}
	if p, _ := s.LoadPending(); p != nil && p.Config != nil && p.Config.Revision > max {
		max = p.Config.Revision
	}
	s.mu.Lock()
	revs := s.historyRevisionsLocked()
	s.mu.Unlock()
	if n := len(revs); n > 0 && revs[n-1] > max {
		max = revs[n-1]
	}
	return max
}

// AppendAudit adds one JSON line, rotating audit.jsonl to audit.jsonl.1 at AuditMaxBytes.
func (s *Store) AppendAudit(e AuditEntry) error {
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	s.mu.Lock()
	defer s.mu.Unlock()
	if fi, err := os.Stat(s.auditPath()); err == nil && fi.Size()+int64(len(line)) > AuditMaxBytes {
		os.Remove(s.auditPath() + ".1")
		if err := os.Rename(s.auditPath(), s.auditPath()+".1"); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(s.auditPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.Write(line)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

// ReadAudit returns the newest limit entries (oldest first among them), reading the rotated file when needed.
func (s *Store) ReadAudit(limit int) []AuditEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []AuditEntry
	for _, p := range []string{s.auditPath() + ".1", s.auditPath()} {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for _, ln := range strings.Split(string(b), "\n") {
			if strings.TrimSpace(ln) == "" {
				continue
			}
			var e AuditEntry
			if json.Unmarshal([]byte(ln), &e) == nil {
				all = append(all, e)
			}
		}
	}
	if limit > 0 && len(all) > limit {
		all = all[len(all)-limit:]
	}
	return all
}
