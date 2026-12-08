package notify

import (
	"strings"
	"testing"

	"github.com/bgp-bot/internal/config"
	"github.com/bgp-bot/internal/findings"
)

func billing() config.Team {
	return config.Team{
		Name:  "billing",
		Slack: config.Slack{AlertsChannel: "C0APRM6PLU9", UserGroup: "S0AUFU55M9V"},
	}
}

func shadowBilling() config.Team {
	t := billing()
	t.Slack.ShadowChannel = "C0CQQ6YCP2Q"
	return t
}

func webhookFinding() findings.Finding {
	return findings.Finding{
		Team: "billing", Source: "abacus", Class: "stripe webhook timeout",
		Severity: "error", Title: "Stripe webhooks timing out",
		Summary: "12 deliveries exceeded the 30s deadline.", Count: 12,
	}
}

func TestNewFindingPingsTheOnCallGroup(t *testing.T) {
	msgs := Messages(billing(), []findings.Action{
		{Kind: findings.New, Finding: webhookFinding()},
	}, nil)

	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	if !strings.Contains(msgs[0].Text, "<!subteam^S0AUFU55M9V>") {
		t.Errorf("message does not ping the user group: %s", msgs[0].Text)
	}
	if !strings.Contains(msgs[0].Text, "Stripe webhooks timing out") {
		t.Errorf("message omits the title: %s", msgs[0].Text)
	}
	if msgs[0].Channel != "C0APRM6PLU9" {
		t.Errorf("channel = %q, want the alerts channel", msgs[0].Channel)
	}
}

func TestRecoveryDoesNotPingAnyone(t *testing.T) {
	// Good news is not worth interrupting the on-call for. Paging someone
	// to tell them nothing is wrong is exactly how a bot gets muted.
	msgs := Messages(billing(), []findings.Action{
		{Kind: findings.Recovered, Finding: webhookFinding(), Reason: "absent for 2 consecutive review cycles"},
	}, nil)

	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	if strings.Contains(msgs[0].Text, "<!subteam^") {
		t.Errorf("recovery message pings the group: %s", msgs[0].Text)
	}
	if !strings.Contains(strings.ToLower(msgs[0].Text), "recover") {
		t.Errorf("recovery message does not say it recovered: %s", msgs[0].Text)
	}
}

func TestEscalationSaysWhyItBrokeSuppression(t *testing.T) {
	// Without the reason, a re-notification about something already
	// reported looks like the bot malfunctioning.
	msgs := Messages(billing(), []findings.Action{
		{Kind: findings.Escalated, Finding: webhookFinding(), Reason: "rate increased by an order of magnitude"},
	}, nil)

	if !strings.Contains(msgs[0].Text, "rate increased by an order of magnitude") {
		t.Errorf("escalation omits its reason: %s", msgs[0].Text)
	}
}

func TestOngoingIsDistinguishableFromNew(t *testing.T) {
	newMsg := Messages(billing(), []findings.Action{{Kind: findings.New, Finding: webhookFinding()}}, nil)
	ongoing := Messages(billing(), []findings.Action{{Kind: findings.Ongoing, Finding: webhookFinding()}}, nil)

	if newMsg[0].Text == ongoing[0].Text {
		t.Error("a still-ongoing problem reads identically to a fresh discovery")
	}
	if !strings.Contains(strings.ToLower(ongoing[0].Text), "still") {
		t.Errorf("ongoing message does not convey that it is continuing: %s", ongoing[0].Text)
	}
}

func TestShadowModeIsLabelledAndNeverPings(t *testing.T) {
	// During the trial the bot posts to a scratch channel. Pinging the real
	// on-call group from there would defeat the point of shadowing, and an
	// unlabelled message could be mistaken for a live alert.
	msgs := Messages(shadowBilling(), []findings.Action{
		{Kind: findings.New, Finding: webhookFinding()},
	}, nil)

	if msgs[0].Channel != "C0CQQ6YCP2Q" {
		t.Errorf("channel = %q, want the shadow channel", msgs[0].Channel)
	}
	if strings.Contains(msgs[0].Text, "<!subteam^") {
		t.Errorf("shadow message pings the real on-call group: %s", msgs[0].Text)
	}
	if !strings.Contains(strings.ToLower(msgs[0].Text), "shadow") {
		t.Errorf("shadow message is not labelled as such: %s", msgs[0].Text)
	}
}

func TestSeverityIsVisibleAtAGlance(t *testing.T) {
	for _, sev := range []string{"info", "warn", "error", "critical"} {
		f := webhookFinding()
		f.Severity = sev
		msgs := Messages(billing(), []findings.Action{{Kind: findings.New, Finding: f}}, nil)
		if !strings.Contains(strings.ToLower(msgs[0].Text), sev) {
			t.Errorf("severity %q does not appear in the message: %s", sev, msgs[0].Text)
		}
	}
}

func TestEvidenceIsIncluded(t *testing.T) {
	// A finding the on-call cannot verify is a finding they have to redo
	// from scratch.
	f := webhookFinding()
	f.Evidence = []string{"timeout after 30s calling stripe"}
	msgs := Messages(billing(), []findings.Action{{Kind: findings.New, Finding: f}}, nil)

	if !strings.Contains(msgs[0].Text, "timeout after 30s calling stripe") {
		t.Errorf("evidence is missing from the message: %s", msgs[0].Text)
	}
}

func TestUnavailableSourcesAreCalledOut(t *testing.T) {
	// A quiet cycle means something different when evidence could not be read.
	msgs := Messages(billing(), nil, []string{"grafana: connection refused"})

	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1 reporting the gap", len(msgs))
	}
	if !strings.Contains(msgs[0].Text, "grafana") {
		t.Errorf("message does not name the unreachable source: %s", msgs[0].Text)
	}
}

func TestQuietCycleWithEverythingHealthySaysNothing(t *testing.T) {
	// The single most important property. A bot that posts "all clear"
	// every 30 minutes is 48 interruptions a day that carry no information,
	// and the team will mute it within a week.
	if msgs := Messages(billing(), nil, nil); len(msgs) != 0 {
		t.Errorf("got %d messages for a clean cycle, want silence: %+v", len(msgs), msgs)
	}
}

func TestEachFindingIsItsOwnMessage(t *testing.T) {
	// Separate messages so each can be threaded, reacted to, and discussed
	// independently.
	acts := []findings.Action{
		{Kind: findings.New, Finding: webhookFinding()},
		{Kind: findings.New, Finding: findings.Finding{
			Team: "billing", Source: "legacy-billing", Class: "invoice render failure",
			Severity: "warn", Title: "Invoice rendering failed",
		}},
	}

	msgs := Messages(billing(), acts, nil)

	if len(msgs) != 2 {
		t.Fatalf("got %d messages, want one per finding", len(msgs))
	}
	if msgs[0].Text == msgs[1].Text {
		t.Error("both findings produced identical text")
	}
}
