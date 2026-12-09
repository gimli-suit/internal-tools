package cycle

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bgp-bot/internal/config"
	"github.com/bgp-bot/internal/findings"
	"github.com/bgp-bot/internal/review"
	"github.com/bgp-bot/internal/slack"
)

var epoch = time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)

// fakeReviewer returns canned findings and records the tracker it was given.
type fakeReviewer struct {
	mu       sync.Mutex
	observed []findings.Finding
	err      error
	calls    int
}

func (f *fakeReviewer) Run(ctx context.Context, team config.Team, now time.Time) (review.Observation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return review.Observation{}, f.err
	}
	return review.Observation{Findings: f.observed}, nil
}

// fakePoster records posts and can be made to fail.
type fakePoster struct {
	mu     sync.Mutex
	posted []slack.Message
	failAt int // 1-based index of the post that fails; 0 means never
}

func (f *fakePoster) PostMessage(ctx context.Context, m slack.Message) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posted = append(f.posted, m)
	if f.failAt > 0 && len(f.posted) == f.failAt {
		return "", fmt.Errorf("slack is down")
	}
	return "1.0", nil
}

func (f *fakePoster) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.posted)
}

func billing() config.Team {
	return config.Team{
		Name:              "billing",
		Slack:             config.Slack{AlertsChannel: "C1", UserGroup: "S1"},
		SuppressionWindow: 4 * time.Hour,
	}
}

func webhookFinding() findings.Finding {
	return findings.Finding{
		Team: "billing", Source: "abacus", Class: "stripe webhook timeout",
		Severity: "error", Title: "Stripe webhooks timing out", Count: 12,
	}
}

func newRunner(t *testing.T, rv *fakeReviewer, p *fakePoster) (*Runner, string) {
	t.Helper()
	dir := t.TempDir()
	return &Runner{Reviewer: rv, Poster: p, StateDir: dir}, dir
}

func TestCycleReviewsPostsAndPersists(t *testing.T) {
	rv := &fakeReviewer{observed: []findings.Finding{webhookFinding()}}
	p := &fakePoster{}
	r, dir := newRunner(t, rv, p)

	if err := r.RunTeam(context.Background(), billing(), epoch); err != nil {
		t.Fatalf("RunTeam: %v", err)
	}

	if p.count() != 1 {
		t.Errorf("posted %d messages, want 1", p.count())
	}
	if _, err := os.Stat(filepath.Join(dir, "billing.json")); err != nil {
		t.Errorf("state file was not written: %v", err)
	}
}

func TestSuppressionCarriesAcrossSeparateRuns(t *testing.T) {
	// Each cycle is its own process invocation from a CronJob, so the only
	// thing connecting them is the state file.
	rv := &fakeReviewer{observed: []findings.Finding{webhookFinding()}}
	p := &fakePoster{}
	r, dir := newRunner(t, rv, p)

	if err := r.RunTeam(context.Background(), billing(), epoch); err != nil {
		t.Fatalf("first cycle: %v", err)
	}

	// A fresh Runner over the same directory, as a new pod would be.
	r2 := &Runner{Reviewer: rv, Poster: p, StateDir: dir}
	if err := r2.RunTeam(context.Background(), billing(), epoch.Add(30*time.Minute)); err != nil {
		t.Fatalf("second cycle: %v", err)
	}

	if p.count() != 1 {
		t.Errorf("posted %d messages across two cycles, want 1 (second suppressed)", p.count())
	}
}

func TestStateIsNotPersistedWhenPostingFails(t *testing.T) {
	// The choice here is between two bad outcomes. Persisting anyway means
	// a finding is marked as reported when nobody saw it — the on-call
	// never hears about a live problem. Not persisting means it may be
	// posted twice. A duplicate is an annoyance; silence is a missed
	// incident, so the duplicate wins.
	rv := &fakeReviewer{observed: []findings.Finding{webhookFinding()}}
	p := &fakePoster{failAt: 1}
	r, dir := newRunner(t, rv, p)

	err := r.RunTeam(context.Background(), billing(), epoch)

	if err == nil {
		t.Fatal("got nil error when posting failed")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "billing.json")); statErr == nil {
		t.Error("state was persisted despite a failed post; the finding would never be reported again")
	}
}

func TestFindingIsRetriedOnTheNextCycleAfterAPostingFailure(t *testing.T) {
	rv := &fakeReviewer{observed: []findings.Finding{webhookFinding()}}
	failing := &fakePoster{failAt: 1}
	r, dir := newRunner(t, rv, failing)
	_ = dir
	_ = r.RunTeam(context.Background(), billing(), epoch) // fails

	working := &fakePoster{}
	r2 := &Runner{Reviewer: rv, Poster: working, StateDir: dir}
	if err := r2.RunTeam(context.Background(), billing(), epoch.Add(30*time.Minute)); err != nil {
		t.Fatalf("retry cycle: %v", err)
	}

	if working.count() != 1 {
		t.Errorf("posted %d on the retry cycle, want 1 — the finding should not have been lost", working.count())
	}
}

func TestQuietCycleStillAdvancesAndPersistsState(t *testing.T) {
	// Recovery depends on counting consecutive quiet cycles, which only
	// works if quiet cycles are recorded.
	rv := &fakeReviewer{observed: []findings.Finding{webhookFinding()}}
	p := &fakePoster{}
	r, _ := newRunner(t, rv, p)
	if err := r.RunTeam(context.Background(), billing(), epoch); err != nil {
		t.Fatalf("seeding cycle: %v", err)
	}

	rv.mu.Lock()
	rv.observed = nil // problem goes away
	rv.mu.Unlock()

	for i := 1; i <= 2; i++ {
		if err := r.RunTeam(context.Background(), billing(), epoch.Add(time.Duration(i)*30*time.Minute)); err != nil {
			t.Fatalf("quiet cycle %d: %v", i, err)
		}
	}

	// Two quiet cycles should have produced a recovery message.
	var recovered bool
	for _, m := range p.posted {
		if strings.Contains(strings.ToLower(m.Text), "recovered") {
			recovered = true
		}
	}
	if !recovered {
		t.Errorf("no recovery posted after two quiet cycles; messages were %d", p.count())
	}
}

func TestReviewFailureDoesNotPersistState(t *testing.T) {
	rv := &fakeReviewer{err: fmt.Errorf("aperture unreachable")}
	p := &fakePoster{}
	r, dir := newRunner(t, rv, p)

	err := r.RunTeam(context.Background(), billing(), epoch)

	if err == nil {
		t.Fatal("got nil error from a failing review")
	}
	if p.count() != 0 {
		t.Errorf("posted %d messages for a failed review, want 0", p.count())
	}
	if _, statErr := os.Stat(filepath.Join(dir, "billing.json")); statErr == nil {
		t.Error("state was persisted for a cycle that never ran")
	}
}

func TestCorruptStateDoesNotStopTheCycle(t *testing.T) {
	// A bad state file would otherwise wedge the bot permanently. Starting
	// over re-reports one cycle's findings, which beats never running.
	rv := &fakeReviewer{observed: []findings.Finding{webhookFinding()}}
	p := &fakePoster{}
	r, dir := newRunner(t, rv, p)
	if err := os.WriteFile(filepath.Join(dir, "billing.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}

	err := r.RunTeam(context.Background(), billing(), epoch)

	if err != nil {
		t.Fatalf("RunTeam should survive corrupt state, got: %v", err)
	}
	if p.count() != 1 {
		t.Errorf("posted %d messages, want 1", p.count())
	}
}

func TestTeamsDoNotShareStateFiles(t *testing.T) {
	rv := &fakeReviewer{observed: []findings.Finding{webhookFinding()}}
	p := &fakePoster{}
	r, dir := newRunner(t, rv, p)

	identity := billing()
	identity.Name = "identity"
	identity.Slack.AlertsChannel = "C2"

	if err := r.RunTeam(context.Background(), billing(), epoch); err != nil {
		t.Fatalf("billing: %v", err)
	}
	if err := r.RunTeam(context.Background(), identity, epoch); err != nil {
		t.Fatalf("identity: %v", err)
	}

	for _, name := range []string{"billing.json", "identity.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("missing per-team state file %s: %v", name, err)
		}
	}
	// Both teams saw the same finding; neither should have suppressed the
	// other's, because fingerprints and state are per team.
	if p.count() != 2 {
		t.Errorf("posted %d messages, want 2 (one per team)", p.count())
	}
}

func TestStateFileNameIsSafeForAwkwardTeamNames(t *testing.T) {
	// A team name is operator-supplied config; it must not be able to steer
	// writes outside the state directory.
	rv := &fakeReviewer{observed: []findings.Finding{webhookFinding()}}
	p := &fakePoster{}
	r, dir := newRunner(t, rv, p)

	evil := billing()
	evil.Name = "../../etc/passwd"

	if err := r.RunTeam(context.Background(), evil, epoch); err != nil {
		t.Fatalf("RunTeam: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("state dir holds %d entries, want 1", len(entries))
	}
	if strings.Contains(entries[0].Name(), "/") || strings.Contains(entries[0].Name(), "..") {
		t.Errorf("state file name %q escapes the state directory", entries[0].Name())
	}
}

func TestConsecutiveFailedCyclesDoNotProduceAFalseRecovery(t *testing.T) {
	// Moved here from review when the tracker moved. Two failed cycles must
	// not look like two quiet cycles: the problem is still live, and an
	// all-clear would be actively misleading.
	rv := &fakeReviewer{observed: []findings.Finding{webhookFinding()}}
	p := &fakePoster{}
	r, dir := newRunner(t, rv, p)
	if err := r.RunTeam(context.Background(), billing(), epoch); err != nil {
		t.Fatalf("seeding cycle: %v", err)
	}

	broken := &fakeReviewer{err: fmt.Errorf("aperture unreachable")}
	rb := &Runner{Reviewer: broken, Poster: p, StateDir: dir}
	for i := 1; i <= 2; i++ {
		if err := rb.RunTeam(context.Background(), billing(), epoch.Add(time.Duration(i)*30*time.Minute)); err == nil {
			t.Fatalf("failed cycle %d returned nil error", i)
		}
	}

	for _, m := range p.posted {
		if strings.Contains(strings.ToLower(m.Text), "recovered") {
			t.Error("posted a recovery after failed cycles; absence of evidence is not evidence of recovery")
		}
	}
}
