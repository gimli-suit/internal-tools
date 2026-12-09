// Package review runs one service-health review cycle for a team.
//
// It discovers the available MCP tools, asks the model to look for things
// that are broken, converts what comes back into findings, and runs those
// through the team's tracker so only what is worth saying survives.
package review

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/bgp-bot/internal/aperture"
	"github.com/bgp-bot/internal/config"
	"github.com/bgp-bot/internal/findings"
)

// An Analyzer runs one structured model conversation. *aperture.Client
// satisfies it; tests substitute a fake.
type Analyzer interface {
	Converse(ctx context.Context, req aperture.Request, tools aperture.ToolSet, out any) error
}

// A ToolProvider is a discoverable tool surface, satisfied by
// *tools.ToolSet.
type ToolProvider interface {
	aperture.ToolSet
	Discover(ctx context.Context) error
	Unavailable() []string
}

// A Reviewer runs review cycles.
type Reviewer struct {
	LLM   Analyzer
	Tools ToolProvider
	// Effort overrides the model effort for a review. Defaults to medium:
	// this is a scheduled sweep for obvious breakage, not a hard analysis.
	Effort string
}

// An Observation is what one review saw, before any judgement about
// whether it is worth saying.
//
// Deciding that is the tracker's job, and the tracker lives in a different
// process: the reviewer runs with no credentials and no internet egress,
// while the component that holds state and posts to Slack has both. So the
// reviewer reports what is broken and stops there.
type Observation struct {
	// Findings is everything the model reported this cycle, unfiltered.
	Findings []findings.Finding `json:"findings"`
	// Unavailable names evidence sources that could not be read, so a quiet
	// result is not mistaken for a clean bill of health.
	Unavailable []string `json:"unavailable,omitempty"`
}

// modelFinding is the shape the model returns.
type modelFinding struct {
	Source   string   `json:"source"`
	Class    string   `json:"class"`
	Severity string   `json:"severity"`
	Title    string   `json:"title"`
	Summary  string   `json:"summary"`
	Evidence []string `json:"evidence"`
	Count    int64    `json:"count"`
}

type modelReply struct {
	Findings []modelFinding `json:"findings"`
}

// Run performs one review for team at time now.
func (r *Reviewer) Run(ctx context.Context, team config.Team, now time.Time) (Observation, error) {
	// Discovery first: with no reachable evidence source the model would be
	// asked to review nothing and would correctly report no problems, which
	// is indistinguishable from a healthy service.
	if err := r.Tools.Discover(ctx); err != nil {
		return Observation{}, fmt.Errorf("review: %s: %w", team.Name, err)
	}

	effort := r.Effort
	if effort == "" {
		effort = aperture.EffortMedium
	}

	var reply modelReply
	err := r.LLM.Converse(ctx, aperture.Request{
		System: SystemPrompt,
		User:   userPrompt(team, now, r.Tools.Unavailable()),
		Schema: ReplySchema,
		Effort: effort,
	}, r.Tools, &reply)
	if err != nil {
		// An error, never an empty Observation. A failed cycle must not be
		// indistinguishable from a clean one, or two consecutive failures
		// would advance the caller's quiet counters toward a false recovery
		// for a problem that is still live.
		return Observation{}, fmt.Errorf("review: %s: %w", team.Name, err)
	}

	observed := make([]findings.Finding, 0, len(reply.Findings))
	for _, f := range reply.Findings {
		observed = append(observed, findings.Finding{
			Team:     team.Name, // the model is never told to set this
			Source:   f.Source,
			Class:    f.Class,
			Severity: f.Severity,
			Title:    f.Title,
			Summary:  f.Summary,
			Evidence: f.Evidence,
			Count:    f.Count,
		})
	}

	return Observation{
		Findings:    observed,
		Unavailable: r.Tools.Unavailable(),
	}, nil
}

// userPrompt is the volatile half: which team, which sources, what window.
// It is kept out of the system prompt so every team shares one cached
// prefix rather than each paying for its own.
func userPrompt(team config.Team, now time.Time, unavailable []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Review the health of the %s team's services.\n\n", team.Name)
	fmt.Fprintf(&b, "Current time: %s\n", now.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "Window to review: the last 30 minutes.\n\n")

	if len(team.LogSources) > 0 {
		fmt.Fprintf(&b, "Log sources for this team: %s\n", strings.Join(team.LogSources, ", "))
	}
	if len(team.Dashboards) > 0 {
		var uids []string
		for _, d := range team.Dashboards {
			uids = append(uids, d.UID)
		}
		fmt.Fprintf(&b, "Dashboards for this team: %s\n", strings.Join(uids, ", "))
	}
	if len(unavailable) > 0 {
		fmt.Fprintf(&b, "\nUnavailable this cycle (do not infer health from their silence): %s\n",
			strings.Join(unavailable, "; "))
	}
	return b.String()
}

// ReplySchema constrains the model's report.
var ReplySchema = map[string]any{
	"type":                 "object",
	"additionalProperties": false,
	"required":             []string{"findings"},
	"properties": map[string]any{
		"findings": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"source", "class", "severity", "title", "summary", "evidence", "count"},
				"properties": map[string]any{
					"source": map[string]any{
						"type":        "string",
						"description": "Where this was observed, e.g. a log source name or dashboard UID.",
					},
					"class": map[string]any{
						"type": "string",
						"description": "A short, STABLE description of the kind of problem, 2-6 words, " +
							"lower case. Must contain no identifiers, numbers, timestamps, hostnames, " +
							"or counts. Two reports of the same underlying problem must produce an " +
							"identical class string. Good: \"stripe webhook timeout\". " +
							"Bad: \"3 stripe webhook timeouts on abacus-7 at 14:02\".",
					},
					"severity": map[string]any{
						"type": "string",
						"enum": []string{"info", "warn", "error", "critical"},
					},
					"title":   map[string]any{"type": "string", "description": "One-line headline for a human."},
					"summary": map[string]any{"type": "string", "description": "A few sentences: what is happening and what it affects."},
					"evidence": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Verbatim log lines or metric values supporting the finding. Required; do not report anything you cannot evidence.",
					},
					"count": map[string]any{
						"type":        "integer",
						"description": "How many occurrences were observed in the window. Use 1 if not countable.",
					},
				},
			},
		},
	},
}

// SystemPrompt is the stable instruction prefix, identical for every team
// and every cycle so it stays cached.
//
// It deliberately asks for failure detection rather than anomaly detection.
// The services under review are new and have no established baseline, so
// "is this abnormal?" is unanswerable, while "is this broken?" is not.
const SystemPrompt = `You review the health of production services for an on-call engineer and report what looks broken.

You are given read-only tools for querying logs and dashboards. Use them to gather evidence, then report. Never guess at what the data might say — if you did not read it, you do not know it.

## What to report

Report things that are broken, not things that are unusual. These services are new and there is no established baseline, so you cannot tell "unusual" from "normal for this service". You can tell "broken":

- Panics, crashes, stack traces, unhandled exceptions
- Error-level log entries, especially repeated ones
- Failed jobs, failed deliveries, failed payments or charges
- Timeouts, connection failures, dependency errors
- HTTP 5xx responses
- Queues or backlogs growing without recovering
- Anything the service itself describes as an error or failure

## What not to report

- Routine INFO and DEBUG logging
- Warnings that carry no failure, unless they are numerous and worsening
- A single transient blip that already recovered
- Traffic being higher or lower than you expected — you have no baseline, so you cannot know what to expect
- Anything you cannot quote evidence for

## Bias toward silence

This report pages a human. A false alarm costs more than a missed minor issue, because it teaches the team to ignore you — and then the real alert is missed too. When unsure, do not report it. Returning an empty findings list is a perfectly good outcome and means "nothing clearly broken", not "I failed".

Report nothing rather than something weak. Do not pad a quiet cycle.

## The class field

Each finding carries a "class" string used to recognise the same problem across cycles so the on-call is not re-notified about something already reported.

It must be stable: identical for every report of the same underlying problem. Keep it short and generic. Never put identifiers, numbers, timestamps, hostnames, durations, or counts in it — those vary between cycles and would make every report look new. Put that detail in the summary and evidence instead, where it belongs.

## Severity

- critical: customers are affected right now
- error: something is failing but impact is limited or unclear
- warn: degraded, not yet failing
- info: worth knowing, not worth acting on

Be honest rather than dramatic. Inflated severity has the same cost as a false alarm.`
