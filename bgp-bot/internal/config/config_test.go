package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeConfig puts body in a temp config.json and returns its path.
func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("writing temp config: %v", err)
	}
	return path
}

const billingAndIdentity = `{"teams": [
  {
    "name": "billing",
    "slack": {"request_channel": "C04KZREG0DA", "alerts_channel": "C0APRM6PLU9", "usergroup": "S01"},
    "pagerduty": {"schedule_id": "P0A57NK", "escalation_policy_id": "PP10CM3"},
    "log_sources": ["abacus", "legacy-billing"],
    "dashboards": [{"uid": "Y1-z8H8Vk"}],
    "suppression_window": "2h"
  },
  {
    "name": "identity",
    "slack": {"request_channel": "C100", "alerts_channel": "C101", "usergroup": "S02"},
    "pagerduty": {"schedule_id": "P2H5CBI"},
    "log_sources": ["identity"]
  }
]}`

func TestLoadTeamsParsesEveryField(t *testing.T) {
	teams, err := LoadTeams(writeConfig(t, billingAndIdentity))
	if err != nil {
		t.Fatalf("LoadTeams: %v", err)
	}
	if len(teams) != 2 {
		t.Fatalf("got %d teams, want 2", len(teams))
	}

	b := teams[0]
	if b.Name != "billing" {
		t.Errorf("Name = %q, want billing", b.Name)
	}
	if b.Slack.AlertsChannel != "C0APRM6PLU9" {
		t.Errorf("AlertsChannel = %q, want C0APRM6PLU9", b.Slack.AlertsChannel)
	}
	if b.Slack.RequestChannel != "C04KZREG0DA" {
		t.Errorf("RequestChannel = %q, want C04KZREG0DA", b.Slack.RequestChannel)
	}
	if b.Slack.UserGroup != "S01" {
		t.Errorf("UserGroup = %q, want S01", b.Slack.UserGroup)
	}
	if b.PagerDuty.ScheduleID != "P0A57NK" {
		t.Errorf("ScheduleID = %q, want P0A57NK", b.PagerDuty.ScheduleID)
	}
	if b.PagerDuty.EscalationPolicyID != "PP10CM3" {
		t.Errorf("EscalationPolicyID = %q, want PP10CM3", b.PagerDuty.EscalationPolicyID)
	}
	if got, want := strings.Join(b.LogSources, ","), "abacus,legacy-billing"; got != want {
		t.Errorf("LogSources = %q, want %q", got, want)
	}
	if len(b.Dashboards) != 1 || b.Dashboards[0].UID != "Y1-z8H8Vk" {
		t.Errorf("Dashboards = %+v, want one with UID Y1-z8H8Vk", b.Dashboards)
	}
	if b.SuppressionWindow != 2*time.Hour {
		t.Errorf("SuppressionWindow = %v, want 2h", b.SuppressionWindow)
	}
}

func TestSuppressionWindowDefaultsWhenOmitted(t *testing.T) {
	teams, err := LoadTeams(writeConfig(t, billingAndIdentity))
	if err != nil {
		t.Fatalf("LoadTeams: %v", err)
	}

	// identity omits suppression_window. Defaulting to zero would mean the
	// bot suppresses nothing and reports every finding every cycle.
	if got := teams[1].SuppressionWindow; got != DefaultSuppressionWindow {
		t.Errorf("SuppressionWindow = %v, want default %v", got, DefaultSuppressionWindow)
	}
}

func TestShadowChannelDivertsEveryPost(t *testing.T) {
	// During the shadow period the bot must be incapable of posting to the
	// real alerts channel, rather than relying on someone remembering to
	// point the config somewhere safe.
	body := `{"teams": [{"name": "billing",
		"slack": {"alerts_channel": "C0APRM6PLU9", "shadow_channel": "C0CQQ6YCP2Q"}}]}`

	teams, err := LoadTeams(writeConfig(t, body))
	if err != nil {
		t.Fatalf("LoadTeams: %v", err)
	}

	if got := teams[0].PostChannel(); got != "C0CQQ6YCP2Q" {
		t.Errorf("PostChannel() = %q, want the shadow channel", got)
	}
	if !teams[0].Shadow() {
		t.Error("Shadow() = false, want true when shadow_channel is set")
	}
}

func TestWithoutShadowChannelPostsGoToAlerts(t *testing.T) {
	teams, err := LoadTeams(writeConfig(t, billingAndIdentity))
	if err != nil {
		t.Fatalf("LoadTeams: %v", err)
	}

	if got := teams[0].PostChannel(); got != "C0APRM6PLU9" {
		t.Errorf("PostChannel() = %q, want the alerts channel", got)
	}
	if teams[0].Shadow() {
		t.Error("Shadow() = true with no shadow_channel configured")
	}
}

func TestShadowChannelIsExemptFromCollisionCheck(t *testing.T) {
	// Several teams may shadow into one scratch channel while being dialled
	// in; that is not the routing ambiguity the check exists to catch,
	// because the bot never listens for events there.
	body := `{"teams": [
		{"name": "billing", "slack": {"alerts_channel": "C1", "shadow_channel": "C0CQQ6YCP2Q"}},
		{"name": "identity", "slack": {"alerts_channel": "C2", "shadow_channel": "C0CQQ6YCP2Q"}}]}`

	if _, err := LoadTeams(writeConfig(t, body)); err != nil {
		t.Errorf("LoadTeams rejected a shared shadow channel: %v", err)
	}
}

func TestLoadTeamsRejectsInvalidConfigs(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		wantErr   string
		rationale string
	}{
		{
			name:      "no teams",
			body:      `{"teams": []}`,
			wantErr:   "no teams",
			rationale: "a bot configured for nobody is a silent no-op, not a valid state",
		},
		{
			name:      "missing name",
			body:      `{"teams": [{"slack": {"alerts_channel": "C1"}}]}`,
			wantErr:   "missing name",
			rationale: "the name keys routing, logs, and metrics",
		},
		{
			name:      "missing alerts channel",
			body:      `{"teams": [{"name": "billing"}]}`,
			wantErr:   "missing slack.alerts_channel",
			rationale: "with nowhere to post, every finding is silently discarded",
		},
		{
			name: "duplicate team names",
			body: `{"teams": [
				{"name": "billing", "slack": {"alerts_channel": "C1"}},
				{"name": "billing", "slack": {"alerts_channel": "C2"}}]}`,
			wantErr:   "duplicate team name",
			rationale: "two entries under one name make per-team state and routing ambiguous",
		},
		{
			name: "alerts channel shared between teams",
			body: `{"teams": [
				{"name": "billing", "slack": {"alerts_channel": "C1"}},
				{"name": "identity", "slack": {"alerts_channel": "C1"}}]}`,
			wantErr:   "channel C1",
			rationale: "inbound events route by channel ID, so a shared channel has no single owner",
		},
		{
			name: "request channel collides with another team's alerts channel",
			body: `{"teams": [
				{"name": "billing", "slack": {"alerts_channel": "C1"}},
				{"name": "identity", "slack": {"alerts_channel": "C2", "request_channel": "C1"}}]}`,
			wantErr:   "channel C1",
			rationale: "collisions across channel roles break routing just as badly as within one role",
		},
		{
			name:      "unparseable suppression window",
			body:      `{"teams": [{"name": "billing", "slack": {"alerts_channel": "C1"}, "suppression_window": "soon"}]}`,
			wantErr:   "suppression_window",
			rationale: "silently falling back to the default would hide a typo that changes behavior",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadTeams(writeConfig(t, tc.body))
			if err == nil {
				t.Fatalf("got nil error, want one mentioning %q (%s)", tc.wantErr, tc.rationale)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error %q does not mention %q", err, tc.wantErr)
			}
		})
	}
}

func TestLoadTeamsAllowsOneTeamToReuseItsOwnChannel(t *testing.T) {
	// A small team may run requests and alerts through a single channel.
	// That is unambiguous, so it must not trip the collision check.
	body := `{"teams": [{"name": "billing", "slack": {"alerts_channel": "C1", "request_channel": "C1"}}]}`

	if _, err := LoadTeams(writeConfig(t, body)); err != nil {
		t.Errorf("LoadTeams rejected a team reusing its own channel: %v", err)
	}
}
