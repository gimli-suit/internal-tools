package intake

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bgp-bot/internal/aperture"
	"github.com/bgp-bot/internal/config"
)

type fakeAnalyzer struct {
	reply   string
	err     error
	lastReq aperture.Request
}

func (f *fakeAnalyzer) Analyze(ctx context.Context, req aperture.Request, out any) error {
	f.lastReq = req
	if f.err != nil {
		return f.err
	}
	return json.Unmarshal([]byte(f.reply), out)
}

func TestExtractorReturnsADraftFromTheConversation(t *testing.T) {
	a := &fakeAnalyzer{reply: `{
		"title":"Checkout failing for Acme Corp","severity":"Sev2 - High","priority":"P1 - High",
		"customer_name":"Acme Corp","tailnet_id":"acme.com","description":"Card declined on upgrade."}`}
	ex := NewExtractor(a)

	d, err := ex.Extract(context.Background(), billing(), "Acme Corp (acme.com) can't check out")
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}

	if d.CustomerName != "Acme Corp" || d.TailnetID != "acme.com" {
		t.Errorf("draft = %+v", d)
	}
	if !d.Complete() {
		t.Errorf("draft reported incomplete: missing %v", d.Missing())
	}
}

func TestExtractorNormalisesWhatTheModelReturns(t *testing.T) {
	// The schema constrains the dropdowns, but a near-miss must still be
	// repaired rather than written into the issue verbatim.
	a := &fakeAnalyzer{reply: `{
		"title":"x","severity":"high","priority":"p1",
		"customer_name":"  Acme  ","tailnet_id":"acme.com","description":"y"}`}
	ex := NewExtractor(a)

	d, err := ex.Extract(context.Background(), billing(), "anything")
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}

	if d.Severity != Sev2 || d.Priority != P1 {
		t.Errorf("dropdowns not normalised: %q / %q", d.Severity, d.Priority)
	}
	if d.CustomerName != "Acme" {
		t.Errorf("CustomerName = %q, want trimmed", d.CustomerName)
	}
}

func TestEmptyFieldsSurviveAsMissingRatherThanBecomingPlaceholders(t *testing.T) {
	a := &fakeAnalyzer{reply: `{
		"title":"Billing seems down","severity":"Sev3 - Medium","priority":"P2 - Medium",
		"customer_name":"","tailnet_id":"","description":"Someone asked if billing is broken."}`}
	ex := NewExtractor(a)

	d, _ := ex.Extract(context.Background(), billing(), "is billing broken?")

	if got := d.Missing(); len(got) != 2 {
		t.Errorf("Missing() = %v, want both identity fields", got)
	}
}

func TestPromptForbidsInventingIdentityFields(t *testing.T) {
	// The single most important instruction. A fabricated tailnet ID is
	// worse than a blank one, because someone will act on it.
	a := &fakeAnalyzer{reply: `{"title":"x","severity":"Sev3 - Medium","priority":"P2 - Medium","customer_name":"","tailnet_id":"","description":"y"}`}
	ex := NewExtractor(a)

	ex.Extract(context.Background(), billing(), "anything")

	sys := strings.ToLower(a.lastReq.System)
	for _, want := range []string{"never", "invent", "empty"} {
		if !strings.Contains(sys, want) {
			t.Errorf("system prompt does not contain %q; it must forbid guessing identity fields", want)
		}
	}
	if !strings.Contains(sys, "unknown") {
		t.Error("system prompt does not warn against placeholder answers like \"unknown\"")
	}
}

func TestPromptBiasesSeverityDownward(t *testing.T) {
	a := &fakeAnalyzer{reply: `{"title":"x","severity":"Sev3 - Medium","priority":"P2 - Medium","customer_name":"c","tailnet_id":"t","description":"y"}`}
	ex := NewExtractor(a)

	ex.Extract(context.Background(), billing(), "anything")

	sys := strings.ToLower(a.lastReq.System)
	if !strings.Contains(sys, "sev1") || !strings.Contains(sys, "triage") {
		t.Errorf("system prompt does not constrain the top severity or defer to triage:\n%s", a.lastReq.System)
	}
}

func TestConversationGoesInTheUserTurnNotTheSystemPrompt(t *testing.T) {
	// Cache prefix order is tools -> system -> messages. A system prompt
	// identical for every request keeps one cached prefix across all of
	// them; putting the conversation there would defeat it entirely.
	a := &fakeAnalyzer{reply: `{"title":"x","severity":"Sev3 - Medium","priority":"P2 - Medium","customer_name":"c","tailnet_id":"t","description":"y"}`}
	ex := NewExtractor(a)

	ex.Extract(context.Background(), billing(), "UNIQUE-REQUEST-TEXT")

	if strings.Contains(a.lastReq.System, "UNIQUE-REQUEST-TEXT") {
		t.Error("the conversation is in the system prompt; every request would miss the cache")
	}
	if !strings.Contains(a.lastReq.User, "UNIQUE-REQUEST-TEXT") {
		t.Error("the conversation never reached the user turn")
	}
}

func TestSchemaConstrainsTheDropdownsToTemplateOptions(t *testing.T) {
	a := &fakeAnalyzer{reply: `{"title":"x","severity":"Sev3 - Medium","priority":"P2 - Medium","customer_name":"c","tailnet_id":"t","description":"y"}`}
	ex := NewExtractor(a)

	ex.Extract(context.Background(), billing(), "anything")

	props := a.lastReq.Schema["properties"].(map[string]any)
	sev := props["severity"].(map[string]any)
	enum, ok := sev["enum"].([]string)
	if !ok || len(enum) != 4 {
		t.Fatalf("severity enum = %v, want the four template options", sev["enum"])
	}
	if enum[0] != Sev1 || enum[3] != Sev4 {
		t.Errorf("severity enum does not match the template: %v", enum)
	}
}

func TestExtractorErrorIsSurfaced(t *testing.T) {
	// A failed extraction must not look like an empty draft, or the bot
	// would ask the requester for fields it never actually looked for.
	a := &fakeAnalyzer{err: errExtract}
	ex := NewExtractor(a)

	if _, err := ex.Extract(context.Background(), billing(), "anything"); err == nil {
		t.Fatal("got nil error from a failing model call")
	}
}

var errExtract = &extractError{}

type extractError struct{}

func (e *extractError) Error() string { return "aperture unreachable" }

// billing() is defined in handler_test.go; this keeps the linter happy if
// that file is ever split out.
var _ = config.Team{}
