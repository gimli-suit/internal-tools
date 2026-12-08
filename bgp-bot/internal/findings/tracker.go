package findings

import (
	"sort"
	"strconv"
	"strings"
	"time"
)

// Kind is what the bot should do about a finding this cycle.
type Kind int

const (
	// New means the problem has not been reported recently; post it.
	New Kind = iota
	// Ongoing means a previously reported problem is still happening after
	// the suppression window elapsed. Worth saying again, but it should not
	// read like a fresh discovery.
	Ongoing
	// Escalated means a suppressed problem changed materially for the worse,
	// so it breaks out of its suppression window.
	Escalated
	// Recovered means a previously reported problem has stopped appearing.
	Recovered
)

// quietCyclesToRecover is how many consecutive review cycles a reported
// problem must be absent before the bot calls it recovered. One is too
// eager: a single empty window is often just a gap in traffic, and a
// premature all-clear is worse than staying quiet.
const quietCyclesToRecover = 2

func (k Kind) String() string {
	switch k {
	case New:
		return "New"
	case Ongoing:
		return "Ongoing"
	case Escalated:
		return "Escalated"
	case Recovered:
		return "Recovered"
	}
	return "Kind(?)"
}

// escalationFactor is how much the occurrence count must multiply by within
// the suppression window before the bot speaks up again. An order of
// magnitude is deliberately coarse: anything tighter re-pings the on-call
// for ordinary variance, which is the failure mode suppression exists to
// prevent.
const escalationFactor = 10

// An Action is the tracker's verdict on one finding.
type Action struct {
	Kind    Kind
	Finding Finding
	Reason  string
}

// state is what the tracker remembers about one fingerprint between cycles.
type state struct {
	reportedAt       time.Time
	reportedRate     int64   // Count as of the last time we posted about it
	reportedSeverity string  // Severity as of the last time we posted about it
	finding          Finding // last seen form, used to describe a recovery
	quiet            int     // consecutive cycles this fingerprint was absent
}

// severityRank orders severities so the tracker can tell "getting worse"
// from "getting better". Unknown values rank lowest, so a garbled severity
// from the model can never manufacture an escalation.
func severityRank(s string) int {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "info":
		return 1
	case "warn", "warning":
		return 2
	case "error":
		return 3
	case "critical", "fatal":
		return 4
	}
	return 0
}

// A Tracker decides which of a cycle's findings are worth posting, given
// what it has already reported.
type Tracker struct {
	window time.Duration
	seen   map[string]*state
}

// NewTracker returns a Tracker that suppresses repeat reports of the same
// finding for window.
func NewTracker(window time.Duration) *Tracker {
	return &Tracker{window: window, seen: map[string]*state{}}
}

// worsened reports whether f has changed enough since it was last posted to
// justify interrupting its suppression window, and why.
func worsened(prior *state, f Finding) (bool, string) {
	if severityRank(f.Severity) > severityRank(prior.reportedSeverity) {
		return true, "severity rose from " + prior.reportedSeverity + " to " + f.Severity
	}
	if prior.reportedRate > 0 && f.Count >= prior.reportedRate*escalationFactor {
		return true, "rate increased by an order of magnitude"
	}
	return false, ""
}

// Observe takes the findings from one review cycle and reports what to do
// about each.
func (t *Tracker) Observe(now time.Time, fs []Finding) []Action {
	var acts []Action
	present := make(map[string]bool, len(fs))

	for _, f := range fs {
		fp := f.Fingerprint()
		present[fp] = true
		prior, ok := t.seen[fp]

		kind, reason := New, ""
		if ok {
			worse, why := worsened(prior, f)
			switch {
			case worse:
				kind, reason = Escalated, why
			case now.Sub(prior.reportedAt) < t.window:
				prior.quiet = 0
				continue // suppressed: reported recently and nothing changed
			default:
				kind = Ongoing
			}
		}

		t.seen[fp] = &state{
			reportedAt:       now,
			reportedRate:     f.Count,
			reportedSeverity: f.Severity,
			finding:          f,
		}
		acts = append(acts, Action{Kind: kind, Finding: f, Reason: reason})
	}

	acts = append(acts, t.reapRecovered(present)...)
	return acts
}

// reapRecovered advances the quiet counter for every tracked problem absent
// from this cycle, and reports the ones that have been gone long enough.
// A recovered fingerprint is forgotten, so if the problem returns it is
// reported as new rather than silently suppressed.
func (t *Tracker) reapRecovered(present map[string]bool) []Action {
	// Sorted, not map order: several problems can recover in the same cycle,
	// and the resulting Slack messages should not shuffle between runs.
	absent := make([]string, 0, len(t.seen))
	for fp := range t.seen {
		if !present[fp] {
			absent = append(absent, fp)
		}
	}
	sort.Strings(absent)

	var acts []Action
	for _, fp := range absent {
		st := t.seen[fp]
		st.quiet++
		if st.quiet < quietCyclesToRecover {
			continue
		}
		acts = append(acts, Action{
			Kind:    Recovered,
			Finding: st.finding,
			Reason:  "absent for " + strconv.Itoa(st.quiet) + " consecutive review cycles",
		})
		delete(t.seen, fp)
	}
	return acts
}
