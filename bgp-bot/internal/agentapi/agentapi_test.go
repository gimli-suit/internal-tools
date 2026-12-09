package agentapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bgp-bot/internal/config"
	"github.com/bgp-bot/internal/findings"
	"github.com/bgp-bot/internal/review"
)

var epoch = time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)

type fakeReviewer struct {
	obs      review.Observation
	err      error
	lastTeam config.Team
	lastNow  time.Time
	calls    int
}

func (f *fakeReviewer) Run(ctx context.Context, team config.Team, now time.Time) (review.Observation, error) {
	f.calls++
	f.lastTeam, f.lastNow = team, now
	return f.obs, f.err
}

func webhookFinding() findings.Finding {
	return findings.Finding{
		Team: "billing", Source: "abacus", Class: "stripe webhook timeout",
		Severity: "error", Title: "Stripe webhooks timing out",
		Summary:  "12 deliveries exceeded the deadline.",
		Evidence: []string{"timeout after 30s"}, Count: 12,
	}
}

func billing() config.Team {
	return config.Team{
		Name:              "billing",
		LogSources:        []string{"abacus"},
		SuppressionWindow: 4 * time.Hour,
	}
}

const token = "shared-secret"

func start(t *testing.T, rv *fakeReviewer) *Client {
	t.Helper()
	srv := httptest.NewServer(NewServer(rv, token))
	t.Cleanup(srv.Close)
	return NewClient(srv.URL, token, srv.Client())
}

func TestObservationRoundTripsOverHTTP(t *testing.T) {
	rv := &fakeReviewer{obs: review.Observation{
		Findings:    []findings.Finding{webhookFinding()},
		Unavailable: []string{"grafana: connection refused"},
	}}
	c := start(t, rv)

	obs, err := c.Run(context.Background(), billing(), epoch)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(obs.Findings) != 1 {
		t.Fatalf("got %d findings, want 1", len(obs.Findings))
	}
	got := obs.Findings[0]
	if got.Class != "stripe webhook timeout" || got.Count != 12 || got.Severity != "error" {
		t.Errorf("finding did not survive the round trip: %+v", got)
	}
	if len(got.Evidence) != 1 || got.Evidence[0] != "timeout after 30s" {
		t.Errorf("evidence did not survive: %v", got.Evidence)
	}
	if len(obs.Unavailable) != 1 {
		t.Errorf("Unavailable did not survive: %v", obs.Unavailable)
	}
}

func TestTeamConfigReachesTheAgent(t *testing.T) {
	// The agent holds no config of its own: it reviews whichever team the
	// caller names, so the team must cross the wire intact.
	rv := &fakeReviewer{}
	c := start(t, rv)

	if _, err := c.Run(context.Background(), billing(), epoch); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if rv.lastTeam.Name != "billing" {
		t.Errorf("agent saw team %q, want billing", rv.lastTeam.Name)
	}
	if len(rv.lastTeam.LogSources) != 1 || rv.lastTeam.LogSources[0] != "abacus" {
		t.Errorf("agent saw log sources %v, want [abacus]", rv.lastTeam.LogSources)
	}
	if !rv.lastNow.Equal(epoch) {
		t.Errorf("agent saw time %v, want %v", rv.lastNow, epoch)
	}
}

func TestRequestWithoutTheTokenIsRejected(t *testing.T) {
	// The agent has no credentials, but it can spend money and read
	// customer data on request, so it must not answer to any pod that can
	// reach it.
	rv := &fakeReviewer{}
	srv := httptest.NewServer(NewServer(rv, token))
	t.Cleanup(srv.Close)

	wrong := NewClient(srv.URL, "not-the-token", srv.Client())
	_, err := wrong.Run(context.Background(), billing(), epoch)

	if err == nil {
		t.Fatal("got nil error from an unauthenticated call")
	}
	if rv.calls != 0 {
		t.Errorf("reviewer ran %d times for an unauthenticated call, want 0", rv.calls)
	}
}

func TestAgentErrorSurfacesToTheCaller(t *testing.T) {
	// A failed review must not reach the caller as an empty observation:
	// that is indistinguishable from a healthy service and would advance
	// the caller's quiet counters toward a false recovery.
	rv := &fakeReviewer{err: fmt.Errorf("aperture unreachable")}
	c := start(t, rv)

	_, err := c.Run(context.Background(), billing(), epoch)

	if err == nil {
		t.Fatal("got nil error from a failing review")
	}
	if !strings.Contains(err.Error(), "aperture unreachable") {
		t.Errorf("error %q does not carry the agent's reason", err)
	}
}

func TestUnreachableAgentIsAnError(t *testing.T) {
	c := NewClient("http://127.0.0.1:1", token, &http.Client{Timeout: time.Second})

	if _, err := c.Run(context.Background(), billing(), epoch); err == nil {
		t.Fatal("got nil error when the agent was unreachable")
	}
}

func TestHealthEndpointNeedsNoToken(t *testing.T) {
	// The kubelet probes it and has no credentials.
	srv := httptest.NewServer(NewServer(&fakeReviewer{}, token))
	t.Cleanup(srv.Close)

	resp, err := srv.Client().Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /healthz = %d, want 200", resp.StatusCode)
	}
}
