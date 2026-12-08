// Package findings deduplicates the anomalies reported by a review cycle.
//
// A review runs every 30 minutes, and an ongoing problem shows up in every
// cycle until someone fixes it. Reporting it every time trains the team to
// ignore the bot, so each finding carries a fingerprint that stays stable
// across cycles even though the model rewords its own prose each run.
package findings

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

// A Finding is one anomaly reported by a single review cycle.
type Finding struct {
	Team     string   // team whose config the review ran under
	Source   string   // where it was observed, e.g. "abacus" or "grafana:Y1-z8H8Vk"
	Class    string   // model's short description of the problem kind
	Severity string   // "info", "warn", "error", "critical"
	Title    string   // human-facing headline
	Summary  string   // human-facing detail
	Evidence []string // verbatim log lines or metric values backing the finding
	Count    int64    // occurrences within the review window
}

var (
	uuidRE   = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	digitsRE = regexp.MustCompile(`\d+`)
	spaceRE  = regexp.MustCompile(`\s+`)
)

// normalizeClass strips the detail that varies between otherwise identical
// reports: letter case, run-on whitespace, UUIDs, and any run of digits
// (durations, host ordinals, counts). Without this every cycle looks like a
// brand new problem and nothing is ever suppressed.
func normalizeClass(class string) string {
	s := strings.ToLower(class)
	s = uuidRE.ReplaceAllString(s, "<id>")
	s = digitsRE.ReplaceAllString(s, "<n>")
	s = spaceRE.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

// Fingerprint identifies the underlying problem, not the report of it.
// Severity, Title, Summary, and Count are deliberately excluded: the model
// varies all four between runs describing the same thing.
func (f Finding) Fingerprint() string {
	h := sha256.New()
	for _, part := range []string{f.Team, f.Source, normalizeClass(f.Class)} {
		h.Write([]byte(part))
		h.Write([]byte{0}) // separator that cannot appear in the parts
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}
