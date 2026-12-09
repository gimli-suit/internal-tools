package review

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bgp-bot/internal/aperture"
	"github.com/bgp-bot/internal/config"
)

var epoch = time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)

// fakeAnalyzer stands in for Aperture, returning canned model output and
// recording the request it was given.
type fakeAnalyzer struct {
	reply   string
	err     error
	lastReq aperture.Request
	calls   int
}

func (f *fakeAnalyzer) Converse(ctx context.Context, req aperture.Request, ts aperture.ToolSet, out any) error {
	f.calls++
	f.lastReq = req
	if f.err != nil {
		return f.err
	}
	return json.Unmarshal([]byte(f.reply), out)
}

// fakeTools stands in for the MCP tool surface.
type fakeTools struct {
	discoverErr error
	unavailable []string
	discovered  int
}

func (f *fakeTools) Discover(ctx context.Context) error {
	f.discovered++
	return f.discoverErr
}
func (f *fakeTools) Tools() []aperture.Tool { return nil }
func (f *fakeTools) Unavailable() []string  { return f.unavailable }
func (f *fakeTools) Call(ctx context.Context, name string, args json.RawMessage) (string, error) {
	return "", nil
}

func billingTeam() config.Team {
	return config.Team{
		Name:              "billing",
		LogSources:        []string{"abacus", "legacy-billing"},
		Dashboards:        []config.Dashboard{{UID: "Y1-z8H8Vk"}},
		SuppressionWindow: 4 * time.Hour,
	}
}

func newReviewer(a *fakeAnalyzer, ft *fakeTools) *Reviewer {
	return &Reviewer{LLM: a, Tools: ft}
}

const oneFinding = `{"findings":[{
	"source":"abacus","class":"stripe webhook timeout","severity":"error",
	"title":"Stripe webhooks timing out","summary":"12 deliveries exceeded the deadline.",
	"evidence":["timeout after 30s"],"count":12}]}`

func TestRunReportsAFindingAndAttributesItToTheTeam(t *testing.T) {
	a := &fakeAnalyzer{reply: oneFinding}
	r := newReviewer(a, &fakeTools{})

	obs, err := r.Run(context.Background(), billingTeam(), epoch)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(obs.Findings) != 1 {
		t.Fatalf("got %d findings, want 1: %+v", len(obs.Findings), obs.Findings)
	}
	got := obs.Findings[0]
	if got.Team != "billing" {
		t.Errorf("Team = %q, want billing — the model does not set it, the reviewer must", got.Team)
	}
	if got.Class != "stripe webhook timeout" || got.Count != 12 {
		t.Errorf("finding = %+v, want the model's class and count preserved", got)
	}
}

func TestRunDiscoversToolsBeforeAsking(t *testing.T) {
	ft := &fakeTools{}
	r := newReviewer(&fakeAnalyzer{reply: `{"findings":[]}`}, ft)

	if _, err := r.Run(context.Background(), billingTeam(), epoch); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if ft.discovered != 1 {
		t.Errorf("Discover called %d times, want 1", ft.discovered)
	}
}

func TestUnreachableServersAreReportedNotHidden(t *testing.T) {
	// "No problems found" means something different when half the evidence
	// could not be read, and the on-call needs to know which it was.
	ft := &fakeTools{unavailable: []string{"grafana: connection refused"}}
	r := newReviewer(&fakeAnalyzer{reply: `{"findings":[]}`}, ft)

	obs, err := r.Run(context.Background(), billingTeam(), epoch)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(obs.Unavailable) != 1 || !strings.Contains(obs.Unavailable[0], "grafana") {
		t.Errorf("Unavailable = %v, want the grafana failure surfaced", obs.Unavailable)
	}
}

func TestDiscoveryFailureFailsTheCycle(t *testing.T) {
	ft := &fakeTools{discoverErr: fmt.Errorf("no server reachable")}
	a := &fakeAnalyzer{reply: `{"findings":[]}`}
	r := newReviewer(a, ft)

	_, err := r.Run(context.Background(), billingTeam(), epoch)

	if err == nil {
		t.Fatal("got nil error when no tools were reachable")
	}
	if a.calls != 0 {
		t.Error("asked the model to review with no tools available; it would report no problems")
	}
}

func TestPromptTellsTheModelToKeepClassStable(t *testing.T) {
	// The fingerprint hashes Class. If the model puts IDs, counts, or
	// timestamps in it, every cycle looks new and suppression never fires.
	// The prompt and the fingerprint are two halves of one contract.
	a := &fakeAnalyzer{reply: `{"findings":[]}`}
	r := newReviewer(a, &fakeTools{})

	if _, err := r.Run(context.Background(), billingTeam(), epoch); err != nil {
		t.Fatalf("Run: %v", err)
	}

	sys := strings.ToLower(a.lastReq.System)
	for _, want := range []string{"class", "stable", "identifier"} {
		if !strings.Contains(sys, want) {
			t.Errorf("system prompt never mentions %q; the fingerprint contract is unstated", want)
		}
	}
}

func TestPromptAsksForFailuresNotStatisticalAnomalies(t *testing.T) {
	// The service is new and has no baseline, so "is this abnormal?" is
	// unanswerable; "is this broken?" is not.
	a := &fakeAnalyzer{reply: `{"findings":[]}`}
	r := newReviewer(a, &fakeTools{})

	if _, err := r.Run(context.Background(), billingTeam(), epoch); err != nil {
		t.Fatalf("Run: %v", err)
	}

	sys := strings.ToLower(a.lastReq.System)
	if !strings.Contains(sys, "baseline") {
		t.Error("system prompt does not tell the model there is no baseline to compare against")
	}
	if !strings.Contains(sys, "empty") && !strings.Contains(sys, "nothing") {
		t.Error("system prompt does not make reporting nothing an explicitly acceptable outcome")
	}
}

func TestTeamContextGoesInTheUserTurnNotTheSystemPrompt(t *testing.T) {
	// tools -> system -> messages is the cache prefix order. Keeping the
	// system prompt identical for every team lets them share one cached
	// prefix instead of each paying for their own.
	a := &fakeAnalyzer{reply: `{"findings":[]}`}
	r := newReviewer(a, &fakeTools{})

	if _, err := r.Run(context.Background(), billingTeam(), epoch); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if strings.Contains(a.lastReq.System, "billing") {
		t.Error("system prompt names the team, so each team would get its own cache entry")
	}
	if !strings.Contains(a.lastReq.User, "billing") {
		t.Error("user turn does not say which team is being reviewed")
	}
	if !strings.Contains(a.lastReq.User, "abacus") {
		t.Error("user turn does not say which log sources to review")
	}
}
