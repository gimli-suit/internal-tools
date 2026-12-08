package findings

import (
	"testing"
	"time"
)

var epoch = time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)

func webhookTimeout(count int64) Finding {
	return Finding{
		Team: "billing", Source: "abacus", Class: "stripe webhook timeout",
		Severity: "error", Title: "Stripe webhooks timing out", Count: count,
	}
}

func TestFirstSightingIsReported(t *testing.T) {
	tr := NewTracker(4 * time.Hour)

	acts := tr.Observe(epoch, []Finding{webhookTimeout(12)})

	if len(acts) != 1 {
		t.Fatalf("got %d actions, want 1: %+v", len(acts), acts)
	}
	if acts[0].Kind != New {
		t.Errorf("got kind %v, want New", acts[0].Kind)
	}
}

func TestRepeatWithinWindowIsSuppressed(t *testing.T) {
	tr := NewTracker(4 * time.Hour)
	tr.Observe(epoch, []Finding{webhookTimeout(12)})

	// The next review cycle, 30 minutes later, sees the same ongoing problem.
	acts := tr.Observe(epoch.Add(30*time.Minute), []Finding{webhookTimeout(13)})

	if len(acts) != 0 {
		t.Errorf("got %d actions, want 0 (suppressed): %+v", len(acts), acts)
	}
}

func TestStillBrokenAfterWindowIsResurfaced(t *testing.T) {
	tr := NewTracker(4 * time.Hour)
	tr.Observe(epoch, []Finding{webhookTimeout(12)})

	// Four hours of 30-minute cycles pass with the problem unresolved. The
	// team should hear about it again rather than have it suppressed forever.
	var acts []Action
	for min := 30; min <= 4*60; min += 30 {
		acts = tr.Observe(epoch.Add(time.Duration(min)*time.Minute), []Finding{webhookTimeout(12)})
	}

	if len(acts) != 1 {
		t.Fatalf("got %d actions at the 4h mark, want 1 (resurfaced): %+v", len(acts), acts)
	}
	if acts[0].Kind != Ongoing {
		t.Errorf("got kind %v, want Ongoing", acts[0].Kind)
	}
}

func TestOrderOfMagnitudeRateIncreaseBreaksSuppression(t *testing.T) {
	tr := NewTracker(4 * time.Hour)
	tr.Observe(epoch, []Finding{webhookTimeout(12)})

	// Same problem 30 minutes later, but now 10x the volume. Suppressing this
	// would hide a problem actively getting worse.
	acts := tr.Observe(epoch.Add(30*time.Minute), []Finding{webhookTimeout(120)})

	if len(acts) != 1 {
		t.Fatalf("got %d actions, want 1 (escalated): %+v", len(acts), acts)
	}
	if acts[0].Kind != Escalated {
		t.Errorf("got kind %v, want Escalated", acts[0].Kind)
	}
}

func TestModestRateIncreaseStaysSuppressed(t *testing.T) {
	tr := NewTracker(4 * time.Hour)
	tr.Observe(epoch, []Finding{webhookTimeout(12)})

	// Noise, not a trend. 12 -> 30 is not worth re-pinging the on-call for.
	acts := tr.Observe(epoch.Add(30*time.Minute), []Finding{webhookTimeout(30)})

	if len(acts) != 0 {
		t.Errorf("got %d actions, want 0 (still suppressed): %+v", len(acts), acts)
	}
}

func TestRecoveryReportedAfterTwoQuietCycles(t *testing.T) {
	tr := NewTracker(4 * time.Hour)
	tr.Observe(epoch, []Finding{webhookTimeout(12)})

	// One quiet cycle is not enough: a single empty window is often just a
	// gap in traffic, and a premature all-clear is worse than none.
	if acts := tr.Observe(epoch.Add(30*time.Minute), nil); len(acts) != 0 {
		t.Fatalf("after one quiet cycle got %d actions, want 0: %+v", len(acts), acts)
	}

	acts := tr.Observe(epoch.Add(60*time.Minute), nil)

	if len(acts) != 1 {
		t.Fatalf("after two quiet cycles got %d actions, want 1 (recovered): %+v", len(acts), acts)
	}
	if acts[0].Kind != Recovered {
		t.Errorf("got kind %v, want Recovered", acts[0].Kind)
	}
}

func TestRecoveryReportedOnlyOnce(t *testing.T) {
	tr := NewTracker(4 * time.Hour)
	tr.Observe(epoch, []Finding{webhookTimeout(12)})
	tr.Observe(epoch.Add(30*time.Minute), nil)
	tr.Observe(epoch.Add(60*time.Minute), nil) // recovery posts here

	acts := tr.Observe(epoch.Add(90*time.Minute), nil)

	if len(acts) != 0 {
		t.Errorf("got %d actions on a third quiet cycle, want 0: %+v", len(acts), acts)
	}
}

func TestProblemReturningAfterRecoveryIsNewAgain(t *testing.T) {
	tr := NewTracker(4 * time.Hour)
	tr.Observe(epoch, []Finding{webhookTimeout(12)})
	tr.Observe(epoch.Add(30*time.Minute), nil)
	tr.Observe(epoch.Add(60*time.Minute), nil) // recovered

	// It came back. Within the original suppression window, but the team was
	// told it was over, so this is news again.
	acts := tr.Observe(epoch.Add(90*time.Minute), []Finding{webhookTimeout(12)})

	if len(acts) != 1 {
		t.Fatalf("got %d actions, want 1: %+v", len(acts), acts)
	}
	if acts[0].Kind != New {
		t.Errorf("got kind %v, want New", acts[0].Kind)
	}
}

func TestIntermittentProblemIsNotDeclaredRecovered(t *testing.T) {
	tr := NewTracker(4 * time.Hour)
	tr.Observe(epoch, []Finding{webhookTimeout(12)})

	// Flaps: gone one cycle, back the next, gone again. A naive absence
	// counter would hit two total absences here and post a false all-clear
	// while the problem is still live.
	tr.Observe(epoch.Add(30*time.Minute), nil)
	tr.Observe(epoch.Add(60*time.Minute), []Finding{webhookTimeout(12)})
	acts := tr.Observe(epoch.Add(90*time.Minute), nil)

	for _, a := range acts {
		if a.Kind == Recovered {
			t.Errorf("declared recovery after non-consecutive absences: %+v", a)
		}
	}
}

func TestQuietCyclesForNeverSeenProblemReportNothing(t *testing.T) {
	tr := NewTracker(4 * time.Hour)

	for min := 0; min <= 120; min += 30 {
		if acts := tr.Observe(epoch.Add(time.Duration(min)*time.Minute), nil); len(acts) != 0 {
			t.Fatalf("at %dm got %d actions, want 0: %+v", min, len(acts), acts)
		}
	}
}

func TestSeverityIncreaseBreaksSuppression(t *testing.T) {
	tr := NewTracker(4 * time.Hour)
	warn := webhookTimeout(12)
	warn.Severity = "warn"
	tr.Observe(epoch, []Finding{warn})

	critical := webhookTimeout(12)
	critical.Severity = "critical"
	acts := tr.Observe(epoch.Add(30*time.Minute), []Finding{critical})

	if len(acts) != 1 {
		t.Fatalf("got %d actions, want 1 (escalated): %+v", len(acts), acts)
	}
	if acts[0].Kind != Escalated {
		t.Errorf("got kind %v, want Escalated", acts[0].Kind)
	}
}

func TestSeverityDecreaseStaysSuppressed(t *testing.T) {
	tr := NewTracker(4 * time.Hour)
	critical := webhookTimeout(12)
	critical.Severity = "critical"
	tr.Observe(epoch, []Finding{critical})

	// Getting better is not worth an interrupt.
	warn := webhookTimeout(12)
	warn.Severity = "warn"
	acts := tr.Observe(epoch.Add(30*time.Minute), []Finding{warn})

	if len(acts) != 0 {
		t.Errorf("got %d actions, want 0 (still suppressed): %+v", len(acts), acts)
	}
}
