// Package intake turns a Slack support request into a filled-in
// support-request template.
//
// Two rules run through it. The bot never invents a customer name or a
// tailnet ID — a fabricated tailnet ID is worse than a blank one, because
// someone will act on it. And it never assigns the most severe option by
// default: the Slack ping reaches the on-call either way, so an inflated
// severity in the tracker costs more than a modest one.
package intake

import "strings"

// The exact strings from .github/ISSUE_TEMPLATE/support-request.yml.
// A dropdown value that is not one of these renders as a broken field
// with no error anywhere, so everything is normalised onto this set.
const (
	Sev1 = "Sev1 - Critical"
	Sev2 = "Sev2 - High"
	Sev3 = "Sev3 - Medium"
	Sev4 = "Sev4 - Low"

	P0 = "P0 - Blocker"
	P1 = "P1 - High"
	P2 = "P2 - Medium"
	P3 = "P3 - Low"
)

// Defaults used when the model's answer cannot be recognised.
//
// Deliberately mid-range. A bot that routinely files Sev1/P0 poisons the
// signal those levels exist to carry, and the request is already in front
// of a human via Slack regardless of what the issue says.
const (
	DefaultSeverity = Sev3
	DefaultPriority = P2
)

// What the conversation says about wanting an issue filed.
const (
	WantsYes      = "yes"
	WantsNo       = "no"
	WantsUnstated = "unstated" // nobody has said either way yet
)

// WantsOptions is the enum sent to the model.
var WantsOptions = []string{WantsYes, WantsNo, WantsUnstated}

// SeverityOptions and PriorityOptions are the dropdowns, in template order.
var (
	SeverityOptions = []string{Sev1, Sev2, Sev3, Sev4}
	PriorityOptions = []string{P0, P1, P2, P3}
)

// A Draft is a support request extracted from a Slack conversation.
type Draft struct {
	Title        string `json:"title"`
	Severity     string `json:"severity"`
	Priority     string `json:"priority"`
	CustomerName string `json:"customer_name"`
	TailnetID    string `json:"tailnet_id"`
	Description  string `json:"description"`

	// WantsIssue is what the conversation says about whether the author
	// wants this tracked. Not every message needs an issue, and the
	// author decides rather than the bot — so a request is only filed
	// once this reads WantsYes.
	WantsIssue string `json:"wants_issue"`

	// NotARequest marks chatter: a reaction, a thank-you, a one-word
	// aside. Asking its author for a Tailnet ID is how a bot becomes
	// annoying enough to be removed from the channel. The model decides
	// this as part of the same call, so it costs nothing extra.
	NotARequest bool `json:"not_a_request"`
}

// requiredFields are the template's required fields, in template order,
// paired with their labels as a human would see them on the form. The
// labels are quoted back to the requester in Slack, so they must match
// what that person would otherwise be filling in.
var requiredFields = []struct {
	label string
	get   func(Draft) string
}{
	{"Customer name", func(d Draft) string { return d.CustomerName }},
	{"Tailnet ID", func(d Draft) string { return d.TailnetID }},
	{"Description of issue", func(d Draft) string { return d.Description }},
}

// placeholders are what a model reaches for when told not to invent a
// value. They are treated as absent: filing an issue with "unknown" in a
// required field is exactly what asking the requester is meant to avoid.
var placeholders = map[string]bool{
	"unknown": true, "n/a": true, "na": true, "none": true, "null": true,
	"not provided": true, "not specified": true, "tbd": true, "unspecified": true,
	"-": true, "--": true, "?": true, "": true,
}

// absent reports whether a field value should be treated as not supplied.
// Matched whole, not as a substring: "None Ltd" is a plausible customer.
func absent(v string) bool {
	return placeholders[strings.ToLower(strings.TrimSpace(v))]
}

// Missing lists the required template fields the draft cannot supply,
// by their form labels, in template order.
func (d Draft) Missing() []string {
	var missing []string
	for _, f := range requiredFields {
		if absent(f.get(d)) {
			missing = append(missing, f.label)
		}
	}
	return missing
}

// Complete reports whether the draft can be filed as-is.
func (d Draft) Complete() bool { return len(d.Missing()) == 0 }

// Normalize repairs the dropdowns and trims the free-text fields.
func (d *Draft) Normalize() {
	d.Title = strings.TrimSpace(d.Title)
	d.CustomerName = strings.TrimSpace(d.CustomerName)
	d.TailnetID = strings.TrimSpace(d.TailnetID)
	d.Description = strings.TrimSpace(d.Description)
	d.Severity = NormalizeSeverity(d.Severity)
	d.Priority = NormalizePriority(d.Priority)
}

// NormalizeSeverity maps a loose answer onto an exact dropdown option,
// falling back to DefaultSeverity.
func NormalizeSeverity(s string) string {
	switch key(s) {
	case "sev1", "1", "critical", "sev1critical", "sev1-critical":
		return Sev1
	case "sev2", "2", "high", "sev2high", "sev2-high":
		return Sev2
	case "sev3", "3", "medium", "med", "sev3medium", "sev3-medium":
		return Sev3
	case "sev4", "4", "low", "sev4low", "sev4-low":
		return Sev4
	}
	return DefaultSeverity
}

// NormalizePriority maps a loose answer onto an exact dropdown option,
// falling back to DefaultPriority.
func NormalizePriority(s string) string {
	switch key(s) {
	case "p0", "0", "blocker", "p0blocker", "p0-blocker":
		return P0
	case "p1", "1", "high", "p1high", "p1-high":
		return P1
	case "p2", "2", "medium", "med", "p2medium", "p2-medium":
		return P2
	case "p3", "3", "low", "p3low", "p3-low":
		return P3
	}
	return DefaultPriority
}

// key reduces an answer to a comparable form: lower case, with spaces and
// separators removed, so "Sev 2", "sev2" and "SEV-2" all match.
func key(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch r {
		case ' ', '\t', '_', '.', ':':
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
