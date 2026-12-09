// Package cycle runs one team's review end to end: restore the tracker,
// review, post what survives, persist the tracker again.
//
// Each cycle is a separate process invocation from a CronJob, so the state
// file is the only thing connecting one cycle to the next.
package cycle

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/bgp-bot/internal/config"
	"github.com/bgp-bot/internal/findings"
	"github.com/bgp-bot/internal/notify"
	"github.com/bgp-bot/internal/review"
	"github.com/bgp-bot/internal/slack"
)

// A Reviewer performs one review and reports what it saw.
//
// Satisfied both by *review.Reviewer, which runs in-process, and by
// *agentapi.Client, which calls the agent over HTTP. That is the seam the
// deployment splits along: the reviewer has no credentials and no internet
// egress, this side has both.
type Reviewer interface {
	Run(ctx context.Context, team config.Team, now time.Time) (review.Observation, error)
}

// A Poster sends a Slack message. *slack.Client satisfies it.
type Poster interface {
	PostMessage(ctx context.Context, m slack.Message) (string, error)
}

// A Runner executes review cycles and owns their persisted state.
type Runner struct {
	Reviewer Reviewer
	Poster   Poster
	// StateDir holds one JSON file per team.
	StateDir string
}

// unsafeInName matches anything not allowed in a state file name. Team
// names come from operator-edited config, and a name like "../../etc/passwd"
// must not be able to steer a write outside StateDir.
var unsafeInName = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

// statePath returns the state file for a team, with the name sanitised.
func (r *Runner) statePath(team string) string {
	safe := strings.Trim(unsafeInName.ReplaceAllString(team, "_"), "_")
	if safe == "" {
		safe = "unnamed"
	}
	return filepath.Join(r.StateDir, safe+".json")
}

// RunTeam performs one review cycle for team at time now.
func (r *Runner) RunTeam(ctx context.Context, team config.Team, now time.Time) error {
	path := r.statePath(team.Name)

	tracker := findings.NewTracker(team.SuppressionWindow)
	state, err := findings.Load(path)
	if err != nil {
		// Not fatal. A corrupt or unreadable state file would otherwise
		// wedge the bot permanently; starting over re-reports one cycle's
		// findings, which is a far smaller harm than never running again.
		log.Printf("bgp-bot: %s: starting with empty state: %v", team.Name, err)
	}
	tracker.Restore(state)

	obs, err := r.Reviewer.Run(ctx, team, now)
	if err != nil {
		// State is deliberately not saved, and the tracker is never told
		// about this cycle. Recording it as "nothing observed" would
		// advance the quiet counters toward a false recovery.
		return fmt.Errorf("cycle: %s: %w", team.Name, err)
	}

	// Only now, with a real observation in hand, does the tracker advance.
	actions := tracker.Observe(now, obs.Findings)

	msgs := notify.Messages(team, actions, obs.Unavailable)
	for i, m := range msgs {
		if _, err := r.Poster.PostMessage(ctx, m); err != nil {
			// Also deliberately not saved. The alternative — persisting
			// anyway — marks a finding as reported when nobody saw it, so
			// it is suppressed from here on and the on-call never learns
			// about a live problem. Re-posting a duplicate next cycle is an
			// annoyance; silence is a missed incident.
			return fmt.Errorf("cycle: %s: posting message %d of %d (state not saved, findings will be retried): %w",
				team.Name, i+1, len(msgs), err)
		}
	}

	if err := findings.Save(path, tracker.Snapshot()); err != nil {
		// Everything was posted, so this cycle did its job; the cost is
		// duplicates next time. Worth an error so it gets noticed, since
		// persistent failure here means permanent duplicate posting.
		return fmt.Errorf("cycle: %s: posted %d message(s) but could not save state: %w", team.Name, len(msgs), err)
	}
	return nil
}
