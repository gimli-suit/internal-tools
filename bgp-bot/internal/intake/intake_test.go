package intake

import (
	"strings"
	"testing"
)

func complete() Draft {
	return Draft{
		Title:        "Checkout failing for Acme Corp",
		Severity:     "Sev2 - High",
		Priority:     "P1 - High",
		CustomerName: "Acme Corp",
		TailnetID:    "acme.com",
		Description:  "Card declined on plan upgrade.",
	}
}

func TestCompleteDraftIsMissingNothing(t *testing.T) {
	if got := complete().Missing(); len(got) != 0 {
		t.Errorf("Missing() = %v, want none", got)
	}
	if !complete().Complete() {
		t.Error("Complete() = false for a fully populated draft")
	}
}

func TestMissingNamesTheRequiredFieldsUsingTemplateLabels(t *testing.T) {
	// The labels are what the bot will quote back to the requester in
	// Slack, so they must match the form the person would otherwise fill
	// in — "Tailnet ID", not "tailnet_id".
	d := complete()
	d.CustomerName = ""
	d.TailnetID = "   "

	got := d.Missing()

	want := []string{"Customer name", "Tailnet ID"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("Missing() = %v, want %v in template order", got, want)
	}
	if d.Complete() {
		t.Error("Complete() = true despite missing required fields")
	}
}

func TestDescriptionIsRequiredToo(t *testing.T) {
	d := complete()
	d.Description = ""

	if got := d.Missing(); len(got) != 1 || got[0] != "Description of issue" {
		t.Errorf("Missing() = %v, want [Description of issue]", got)
	}
}

func TestSeverityNormalisesToExactTemplateOptions(t *testing.T) {
	// The dropdown accepts specific strings. "High" renders as a broken
	// field with no error anywhere, so near-misses are repaired rather
	// than passed through.
	cases := map[string]string{
		"Sev2 - High":   "Sev2 - High",
		"sev2 - high":   "Sev2 - High",
		"Sev2":          "Sev2 - High",
		"sev 2":         "Sev2 - High",
		"2":             "Sev2 - High",
		"Sev1 Critical": "Sev1 - Critical",
		"critical":      "Sev1 - Critical",
		"low":           "Sev4 - Low",
		"medium":        "Sev3 - Medium",
	}
	for in, want := range cases {
		if got := NormalizeSeverity(in); got != want {
			t.Errorf("NormalizeSeverity(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPriorityNormalisesToExactTemplateOptions(t *testing.T) {
	cases := map[string]string{
		"P1 - High": "P1 - High",
		"p1":        "P1 - High",
		"P0":        "P0 - Blocker",
		"blocker":   "P0 - Blocker",
		"high":      "P1 - High",
		"medium":    "P2 - Medium",
		"low":       "P3 - Low",
		"3":         "P3 - Low",
	}
	for in, want := range cases {
		if got := NormalizePriority(in); got != want {
			t.Errorf("NormalizePriority(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUnrecognisedSeverityFallsBackConservatively(t *testing.T) {
	// A value the model invented must not become a Sev1. The Slack ping to
	// the on-call fires regardless, so a human sees the request either
	// way; an inflated severity in the tracker costs more than a modest
	// one, because a bot that routinely files Sev1s poisons the signal.
	for _, in := range []string{"", "urgent-ish", "SEV99", "¯\\_(ツ)_/¯"} {
		if got := NormalizeSeverity(in); got != DefaultSeverity {
			t.Errorf("NormalizeSeverity(%q) = %q, want the conservative default %q", in, got, DefaultSeverity)
		}
	}
	for _, in := range []string{"", "soon", "P99"} {
		if got := NormalizePriority(in); got != DefaultPriority {
			t.Errorf("NormalizePriority(%q) = %q, want %q", in, got, DefaultPriority)
		}
	}
}

func TestDefaultsAreNotTheMostSevereOption(t *testing.T) {
	// Guards the reasoning above against a careless edit.
	if strings.HasPrefix(DefaultSeverity, "Sev1") {
		t.Errorf("DefaultSeverity = %q; a bot must not default to Critical", DefaultSeverity)
	}
	if strings.HasPrefix(DefaultPriority, "P0") {
		t.Errorf("DefaultPriority = %q; a bot must not default to Blocker", DefaultPriority)
	}
}

func TestNormaliseDraftRepairsBothDropdowns(t *testing.T) {
	d := Draft{Severity: "critical", Priority: "blocker", Description: "x", CustomerName: "c", TailnetID: "t", Title: "t"}

	d.Normalize()

	if d.Severity != "Sev1 - Critical" {
		t.Errorf("Severity = %q", d.Severity)
	}
	if d.Priority != "P0 - Blocker" {
		t.Errorf("Priority = %q", d.Priority)
	}
}

func TestNormaliseTrimsWhitespaceFromFreeTextFields(t *testing.T) {
	// A model that returns "  Acme Corp\n" would otherwise read as present
	// but render with stray whitespace in the issue.
	d := Draft{
		Title: "  Checkout broken  ", CustomerName: "\tAcme Corp\n",
		TailnetID: " acme.com ", Description: "  details  ",
	}

	d.Normalize()

	if d.CustomerName != "Acme Corp" || d.TailnetID != "acme.com" {
		t.Errorf("fields not trimmed: %q / %q", d.CustomerName, d.TailnetID)
	}
	if d.Title != "Checkout broken" || d.Description != "details" {
		t.Errorf("title/description not trimmed: %q / %q", d.Title, d.Description)
	}
}

func TestPlaceholderAnswersCountAsMissing(t *testing.T) {
	// Models reach for these when told not to invent a value. Treating
	// them as present would file an issue with "unknown" in a required
	// field, which is exactly what asking the requester is meant to avoid.
	for _, placeholder := range []string{"unknown", "Unknown", "N/A", "n/a", "none", "not provided", "-", "TBD"} {
		d := complete()
		d.TailnetID = placeholder
		if got := d.Missing(); len(got) != 1 || got[0] != "Tailnet ID" {
			t.Errorf("TailnetID = %q: Missing() = %v, want [Tailnet ID]", placeholder, got)
		}
	}
}

func TestRealValuesResemblingPlaceholdersAreKept(t *testing.T) {
	// "None Ltd" is a plausible customer name; the check must match whole
	// values, not substrings.
	d := complete()
	d.CustomerName = "None Ltd"
	if got := d.Missing(); len(got) != 0 {
		t.Errorf("Missing() = %v for a real customer name that contains a placeholder word", got)
	}
}
