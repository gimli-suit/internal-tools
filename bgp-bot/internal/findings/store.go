package findings

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// stateVersion is bumped when the on-disk shape changes incompatibly.
const stateVersion = 1

// An Entry is one tracked problem, as persisted.
type Entry struct {
	Fingerprint      string    `json:"fingerprint"`
	ReportedAt       time.Time `json:"reported_at"`
	ReportedRate     int64     `json:"reported_rate"`
	ReportedSeverity string    `json:"reported_severity"`
	Quiet            int       `json:"quiet"`
	Finding          Finding   `json:"finding"`
}

// State is the tracker's memory between runs.
//
// It is a plain JSON file rather than a database: the whole dataset is a few
// hundred fingerprints and timestamps, rewritten once per review cycle, and
// SQLite would mean either a cgo dependency or a large pure-Go one for no
// benefit at this size.
type State struct {
	Version int     `json:"version"`
	Entries []Entry `json:"entries"`
}

// Snapshot returns the tracker's state for persisting. Entries are sorted so
// the file does not churn between runs that changed nothing.
func (t *Tracker) Snapshot() State {
	s := State{Version: stateVersion, Entries: make([]Entry, 0, len(t.seen))}
	for fp, st := range t.seen {
		s.Entries = append(s.Entries, Entry{
			Fingerprint:      fp,
			ReportedAt:       st.reportedAt,
			ReportedRate:     st.reportedRate,
			ReportedSeverity: st.reportedSeverity,
			Quiet:            st.quiet,
			Finding:          st.finding,
		})
	}
	sort.Slice(s.Entries, func(i, j int) bool {
		return s.Entries[i].Fingerprint < s.Entries[j].Fingerprint
	})
	return s
}

// Restore loads previously persisted state, replacing anything the tracker
// currently holds.
func (t *Tracker) Restore(s State) {
	t.seen = make(map[string]*state, len(s.Entries))
	for _, e := range s.Entries {
		t.seen[e.Fingerprint] = &state{
			reportedAt:       e.ReportedAt,
			reportedRate:     e.ReportedRate,
			reportedSeverity: e.ReportedSeverity,
			quiet:            e.Quiet,
			finding:          e.Finding,
		}
	}
}

// Load reads state from path.
//
// A missing file returns empty state and no error: that is a first run. A
// corrupt file returns empty state *and* an error, leaving the bad file in
// place. The caller can then log the problem and carry on rather than
// crash-looping — re-reporting a cycle's worth of findings once is a far
// smaller harm than a bot that will not start.
func Load(path string) (State, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return State{Version: stateVersion}, nil
	}
	if err != nil {
		return State{Version: stateVersion}, fmt.Errorf("findings: reading state %s: %w", path, err)
	}

	var s State
	if err := json.Unmarshal(data, &s); err != nil {
		return State{Version: stateVersion}, fmt.Errorf("findings: state file %s is corrupt (left in place for inspection): %w", path, err)
	}
	if s.Version != stateVersion {
		return State{Version: stateVersion}, fmt.Errorf("findings: state file %s has version %d, want %d; starting fresh", path, s.Version, stateVersion)
	}
	return s, nil
}

// Save writes state to path atomically, so an eviction mid-write cannot
// leave a half-written file that looks like corruption on the next boot.
func Save(path string, s State) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("findings: encoding state: %w", err)
	}

	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".findings-*.tmp")
	if err != nil {
		return fmt.Errorf("findings: creating temp state file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	// Remove the temp file on any path that does not end in a successful
	// rename, so a failed save never litters the state directory.
	defer os.Remove(tmpName)

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("findings: writing temp state file: %w", err)
	}
	// Flush to disk before renaming: rename is atomic with respect to the
	// directory entry, not to the file's contents reaching storage.
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("findings: syncing temp state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("findings: closing temp state file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("findings: replacing %s: %w", path, err)
	}
	return nil
}
