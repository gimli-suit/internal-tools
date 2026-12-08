// Package config loads the bot's per-team configuration.
//
// One deployment serves every team, so config.json holds a teams array and
// the bot routes work to the right entry. This mirrors the mappings array in
// pd-rotation-slack-sync and the projects array in github-deployed-issue-sync.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"time"
)

// DefaultSuppressionWindow is how long a reported finding stays suppressed
// when a team does not configure its own window. Zero would mean no
// suppression at all, which floods the alerts channel.
const DefaultSuppressionWindow = 4 * time.Hour

// Slack identifies the channels and group a team's bot works with.
type Slack struct {
	RequestChannel string `json:"request_channel"`
	AlertsChannel  string `json:"alerts_channel"`
	UserGroup      string `json:"usergroup"`

	// ShadowChannel, when set, receives everything that would otherwise go
	// to AlertsChannel. It exists so a team can run the bot against real
	// traffic and judge its signal-to-noise without anyone having to
	// remember to repoint the config first. Going live is then a one-line
	// deletion rather than a channel swap at the riskiest moment.
	ShadowChannel string `json:"shadow_channel,omitempty"`
}

// PagerDuty identifies a team's on-call rotation.
type PagerDuty struct {
	ScheduleID         string `json:"schedule_id"`
	EscalationPolicyID string `json:"escalation_policy_id,omitempty"`
}

// IncidentIO controls whether declared incidents are watched for a team.
type IncidentIO struct {
	Enabled    bool   `json:"enabled,omitempty"`
	TeamFilter string `json:"team_filter,omitempty"`
}

// KnowledgeBase locates a team's runbook corpus.
type KnowledgeBase struct {
	Type   string `json:"type,omitempty"`
	PageID string `json:"page_id,omitempty"`
}

// Dashboard identifies one Grafana dashboard to review.
type Dashboard struct {
	UID string `json:"uid"`
}

// Team is one tenant's configuration.
type Team struct {
	Name              string        `json:"name"`
	Slack             Slack         `json:"slack"`
	PagerDuty         PagerDuty     `json:"pagerduty"`
	IncidentIO        IncidentIO    `json:"incidentio"`
	KnowledgeBase     KnowledgeBase `json:"knowledge_base"`
	LogSources        []string      `json:"log_sources"`
	Dashboards        []Dashboard   `json:"dashboards"`
	HealthCron        string        `json:"health_cron,omitempty"`
	SummaryCron       string        `json:"summary_cron,omitempty"`
	SuppressionWindow time.Duration `json:"-"`

	// RawSuppressionWindow holds the unparsed "4h" form from JSON.
	RawSuppressionWindow string `json:"suppression_window,omitempty"`
}

// PostChannel is where this team's messages should go: the shadow channel
// while one is configured, otherwise the real alerts channel.
func (t Team) PostChannel() string {
	if t.Slack.ShadowChannel != "" {
		return t.Slack.ShadowChannel
	}
	return t.Slack.AlertsChannel
}

// Shadow reports whether the team is running in shadow mode. Callers should
// label messages accordingly so nobody mistakes a shadow post for a live alert.
func (t Team) Shadow() bool { return t.Slack.ShadowChannel != "" }

type configFile struct {
	Teams []Team `json:"teams"`
}

// LoadTeams reads and validates the teams array from path.
func LoadTeams(path string) ([]Team, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config file %s: %w", path, err)
	}

	var cf configFile
	if err := json.Unmarshal(data, &cf); err != nil {
		return nil, fmt.Errorf("parsing config file %s: %w", path, err)
	}

	if len(cf.Teams) == 0 {
		return nil, fmt.Errorf("config file %s has no teams", path)
	}

	names := map[string]bool{}
	// channelOwner maps a Slack channel ID to the team that claims it.
	// Inbound events are routed by channel ID, so a channel claimed by two
	// teams has no single owner and the bot would answer under whichever
	// config it happened to match first.
	channelOwner := map[string]string{}

	for i := range cf.Teams {
		t := &cf.Teams[i]

		if t.Name == "" {
			return nil, fmt.Errorf("team %d: missing name", i)
		}
		if names[t.Name] {
			return nil, fmt.Errorf("duplicate team name %q", t.Name)
		}
		names[t.Name] = true

		if t.Slack.AlertsChannel == "" {
			return nil, fmt.Errorf("team %q: missing slack.alerts_channel", t.Name)
		}
		for _, ch := range []string{t.Slack.AlertsChannel, t.Slack.RequestChannel} {
			if ch == "" {
				continue
			}
			// A team may use one channel for both roles; only a claim by a
			// different team is ambiguous.
			if owner, ok := channelOwner[ch]; ok && owner != t.Name {
				return nil, fmt.Errorf("channel %s is claimed by both %q and %q", ch, owner, t.Name)
			}
			channelOwner[ch] = t.Name
		}

		t.SuppressionWindow = DefaultSuppressionWindow
		if t.RawSuppressionWindow != "" {
			d, err := time.ParseDuration(t.RawSuppressionWindow)
			if err != nil {
				return nil, fmt.Errorf("team %q: parsing suppression_window %q: %w", t.Name, t.RawSuppressionWindow, err)
			}
			t.SuppressionWindow = d
		}
	}

	return cf.Teams, nil
}
