// Package notify turns a review cycle's outcome into Slack messages.
//
// Two rules shape everything here. A clean cycle produces no message at all:
// 48 "all clear" posts a day carry no information and get the bot muted.
// And the on-call group is pinged only for things that need a human now,
// never for good news.
package notify

import (
	"fmt"
	"strings"

	"github.com/bgp-bot/internal/config"
	"github.com/bgp-bot/internal/findings"
	"github.com/bgp-bot/internal/slack"
)

// severityMarks give the reader the gist before they read a word.
var severityMarks = map[string]string{
	"critical": ":rotating_light:",
	"error":    ":red_circle:",
	"warn":     ":large_yellow_circle:",
	"info":     ":information_source:",
}

// maxEvidenceLines bounds how much raw log text goes into one message.
// Slack truncates long posts and a wall of log lines is unreadable anyway;
// the on-call can query the source for the rest.
const maxEvidenceLines = 3

// maxEvidenceLen trims an individual line. Stack traces and JSON blobs can
// run to kilobytes.
const maxEvidenceLen = 300

// Messages renders one cycle's actions for a team.
//
// Returns nothing when there is nothing to say.
func Messages(team config.Team, actions []findings.Action, unavailable []string) []slack.Message {
	channel := team.PostChannel()
	shadow := team.Shadow()

	var msgs []slack.Message
	for _, a := range actions {
		// One message per finding so each can be threaded and discussed
		// independently rather than buried in a digest.
		msgs = append(msgs, slack.Message{
			Channel: channel,
			Text:    render(team, a, shadow),
		})
	}

	if len(unavailable) > 0 {
		msgs = append(msgs, slack.Message{
			Channel: channel,
			Text: prefix(shadow) + fmt.Sprintf(
				":warning: Could not read some evidence this cycle, so a quiet result is not a clean bill of health: %s",
				strings.Join(unavailable, "; ")),
		})
	}

	return msgs
}

// prefix labels shadow output so nobody mistakes it for a live alert.
func prefix(shadow bool) string {
	if shadow {
		return "`[shadow]` "
	}
	return ""
}

// mention returns the group ping, or nothing in shadow mode — pinging the
// real on-call from a scratch channel would defeat the point of shadowing.
func mention(team config.Team, shadow bool) string {
	if shadow || team.Slack.UserGroup == "" {
		return ""
	}
	return fmt.Sprintf("<!subteam^%s> ", team.Slack.UserGroup)
}

func render(team config.Team, a findings.Action, shadow bool) string {
	f := a.Finding
	var b strings.Builder

	b.WriteString(prefix(shadow))

	switch a.Kind {
	case findings.Recovered:
		// Deliberately unpinged. Interrupting someone to say nothing is
		// wrong is how a bot earns a mute.
		fmt.Fprintf(&b, ":white_check_mark: *Recovered: %s*\n", f.Title)
		fmt.Fprintf(&b, "No longer appearing in `%s` (%s).", f.Source, a.Reason)
		return b.String()

	case findings.Escalated:
		fmt.Fprintf(&b, "%s%s *Escalated: %s*\n", mention(team, shadow), mark(f.Severity), f.Title)
		// Without the reason, a repeat notification about something already
		// reported reads as the bot malfunctioning.
		fmt.Fprintf(&b, "_Previously reported; re-raised because %s._\n", a.Reason)

	case findings.Ongoing:
		fmt.Fprintf(&b, "%s%s *Still broken: %s*\n", mention(team, shadow), mark(f.Severity), f.Title)

	default: // findings.New
		fmt.Fprintf(&b, "%s%s *%s*\n", mention(team, shadow), mark(f.Severity), f.Title)
	}

	fmt.Fprintf(&b, "severity `%s` · source `%s`", strings.ToLower(f.Severity), f.Source)
	if f.Count > 1 {
		fmt.Fprintf(&b, " · %d occurrences", f.Count)
	}
	b.WriteString("\n")

	if f.Summary != "" {
		fmt.Fprintf(&b, "%s\n", f.Summary)
	}
	if ev := evidence(f.Evidence); ev != "" {
		b.WriteString(ev)
	}
	return strings.TrimRight(b.String(), "\n")
}

func mark(severity string) string {
	if m, ok := severityMarks[strings.ToLower(strings.TrimSpace(severity))]; ok {
		return m
	}
	return ":grey_question:"
}

// evidence renders supporting lines, bounded so one noisy finding cannot
// crowd out the rest of the cycle.
func evidence(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	shown := lines
	if len(shown) > maxEvidenceLines {
		shown = shown[:maxEvidenceLines]
	}

	var b strings.Builder
	b.WriteString("```\n")
	for _, l := range shown {
		if len(l) > maxEvidenceLen {
			l = l[:maxEvidenceLen] + "…"
		}
		b.WriteString(l)
		b.WriteString("\n")
	}
	b.WriteString("```")
	if extra := len(lines) - len(shown); extra > 0 {
		fmt.Fprintf(&b, "\n_and %d more line(s)_", extra)
	}
	return b.String()
}
