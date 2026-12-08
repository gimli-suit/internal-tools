package findings

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSuppressionSurvivesARestart(t *testing.T) {
	// The review runs from a CronJob against a pod that can restart at any
	// time. If state is lost, the next cycle re-reports everything already
	// posted — the exact flood suppression exists to prevent, and it would
	// corrupt the signal-to-noise measurement of the shadow period.
	path := filepath.Join(t.TempDir(), "findings.json")

	before := NewTracker(4 * time.Hour)
	if acts := before.Observe(epoch, []Finding{webhookTimeout(12)}); len(acts) != 1 {
		t.Fatalf("first sighting produced %d actions, want 1", len(acts))
	}
	if err := Save(path, before.Snapshot()); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// ... pod restarts ...
	state, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	after := NewTracker(4 * time.Hour)
	after.Restore(state)

	acts := after.Observe(epoch.Add(30*time.Minute), []Finding{webhookTimeout(13)})
	if len(acts) != 0 {
		t.Errorf("after restart got %d actions, want 0 (still suppressed): %+v", len(acts), acts)
	}
}

func TestRestartPreservesEscalationBaseline(t *testing.T) {
	// Rate and severity are what escalation compares against, so they have
	// to survive too, or a restart silently resets the baseline.
	path := filepath.Join(t.TempDir(), "findings.json")

	before := NewTracker(4 * time.Hour)
	before.Observe(epoch, []Finding{webhookTimeout(12)})
	if err := Save(path, before.Snapshot()); err != nil {
		t.Fatalf("Save: %v", err)
	}

	state, _ := Load(path)
	after := NewTracker(4 * time.Hour)
	after.Restore(state)

	acts := after.Observe(epoch.Add(30*time.Minute), []Finding{webhookTimeout(120)})

	if len(acts) != 1 {
		t.Fatalf("got %d actions, want 1 (escalation against the restored baseline)", len(acts))
	}
	if acts[0].Kind != Escalated {
		t.Errorf("got kind %v, want Escalated", acts[0].Kind)
	}
}

func TestRestartPreservesQuietCycleCount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "findings.json")

	before := NewTracker(4 * time.Hour)
	before.Observe(epoch, []Finding{webhookTimeout(12)})
	before.Observe(epoch.Add(30*time.Minute), nil) // one quiet cycle
	if err := Save(path, before.Snapshot()); err != nil {
		t.Fatalf("Save: %v", err)
	}

	state, _ := Load(path)
	after := NewTracker(4 * time.Hour)
	after.Restore(state)

	// The second consecutive quiet cycle, after the restart, should recover.
	acts := after.Observe(epoch.Add(60*time.Minute), nil)

	if len(acts) != 1 || acts[0].Kind != Recovered {
		t.Errorf("got %+v, want a single Recovered action", acts)
	}
}

func TestLoadMissingFileStartsEmpty(t *testing.T) {
	// First ever run has no state file; that is normal, not an error.
	state, err := Load(filepath.Join(t.TempDir(), "absent.json"))
	if err != nil {
		t.Fatalf("Load of a missing file: %v", err)
	}
	if len(state.Entries) != 0 {
		t.Errorf("got %d entries, want 0", len(state.Entries))
	}
}

func TestLoadCorruptFileReportsErrorWithoutLosingItsContents(t *testing.T) {
	// A corrupt state file must not wedge the bot in a crash loop. Load
	// reports the problem and returns empty state so the caller can choose
	// to carry on; the bad file is left on disk to be looked at.
	dir := t.TempDir()
	path := filepath.Join(dir, "findings.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	state, err := Load(path)

	if err == nil {
		t.Error("got nil error loading a corrupt file, want one so the caller can log it")
	}
	if len(state.Entries) != 0 {
		t.Errorf("got %d entries from a corrupt file, want 0", len(state.Entries))
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Errorf("corrupt file was removed; it should be left for inspection: %v", statErr)
	}
}

func TestSaveReplacesAtomicallyAndLeavesNoTempFiles(t *testing.T) {
	// A torn write during a pod eviction would be indistinguishable from
	// corruption on the next boot.
	dir := t.TempDir()
	path := filepath.Join(dir, "findings.json")

	tr := NewTracker(4 * time.Hour)
	tr.Observe(epoch, []Finding{webhookTimeout(12)})
	for i := 0; i < 3; i++ {
		if err := Save(path, tr.Snapshot()); err != nil {
			t.Fatalf("Save %d: %v", i, err)
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "findings.json" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("directory holds %v, want only findings.json", names)
	}
}

func TestSaveThenLoadRoundTripsEveryTrackedField(t *testing.T) {
	path := filepath.Join(t.TempDir(), "findings.json")

	tr := NewTracker(4 * time.Hour)
	tr.Observe(epoch, []Finding{webhookTimeout(12)})

	if err := Save(path, tr.Snapshot()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	state, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if len(state.Entries) != 1 {
		t.Fatalf("got %d entries, want 1", len(state.Entries))
	}
	e := state.Entries[0]
	if e.Fingerprint == "" {
		t.Error("Fingerprint did not survive")
	}
	if !e.ReportedAt.Equal(epoch) {
		t.Errorf("ReportedAt = %v, want %v", e.ReportedAt, epoch)
	}
	if e.ReportedRate != 12 {
		t.Errorf("ReportedRate = %d, want 12", e.ReportedRate)
	}
	if e.ReportedSeverity != "error" {
		t.Errorf("ReportedSeverity = %q, want error", e.ReportedSeverity)
	}
	if e.Finding.Class != "stripe webhook timeout" {
		t.Errorf("Finding.Class = %q, want the original class", e.Finding.Class)
	}
}
