package aperture

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// capture records the request body Aperture would have received.
type capture struct {
	body     map[string]any
	authHdr  string
	path     string
	response string
}

func newStub(t *testing.T, response string) (*capture, *Client) {
	t.Helper()
	c := &capture{response: response}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.path = r.URL.Path
		c.authHdr = r.Header.Get("X-Api-Key")
		json.NewDecoder(r.Body).Decode(&c.body)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(c.response))
	}))
	t.Cleanup(srv.Close)
	return c, New(srv.URL, srv.Client())
}

// textReply wraps body as a Messages API response carrying a single text block.
func textReply(text string) string {
	b, _ := json.Marshal(map[string]any{
		"id": "msg_1", "type": "message", "role": "assistant",
		"model":       "claude-opus-5",
		"content":     []any{map[string]any{"type": "text", "text": text}},
		"stop_reason": "end_turn",
		"usage":       map[string]any{"input_tokens": 10, "output_tokens": 5},
	})
	return string(b)
}

var findingsSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"findings": map[string]any{"type": "array"},
	},
	"required": []string{"findings"},
}

func basicRequest() Request {
	return Request{
		System: "You review billing service health.",
		User:   "Here are the logs.",
		Schema: findingsSchema,
		Effort: EffortMedium,
	}
}

func TestAnalyzeDecodesStructuredReply(t *testing.T) {
	_, c := newStub(t, textReply(`{"findings":[{"title":"Stripe webhook timeouts"}]}`))

	var out struct {
		Findings []struct {
			Title string `json:"title"`
		} `json:"findings"`
	}
	if err := c.Analyze(context.Background(), basicRequest(), &out); err != nil {
		t.Fatalf("Analyze: %v", err)
	}

	if len(out.Findings) != 1 || out.Findings[0].Title != "Stripe webhook timeouts" {
		t.Errorf("got %+v, want one finding titled Stripe webhook timeouts", out.Findings)
	}
}

func TestAnalyzeTargetsApertureWithPlaceholderKey(t *testing.T) {
	// Aperture authenticates by tailnet identity, not by key: corp's
	// workstation configs send a literal "-". Sending a real-looking key
	// would imply a secret the bot does not and should not have.
	cap, c := newStub(t, textReply(`{"findings":[]}`))

	var out map[string]any
	if err := c.Analyze(context.Background(), basicRequest(), &out); err != nil {
		t.Fatalf("Analyze: %v", err)
	}

	if !strings.HasSuffix(cap.path, "/v1/messages") {
		t.Errorf("path = %q, want it to end in /v1/messages", cap.path)
	}
	if cap.authHdr != placeholderAPIKey {
		t.Errorf("x-api-key = %q, want %q", cap.authHdr, placeholderAPIKey)
	}
}

func TestAnalyzeRequestsAdaptiveThinkingAndEffort(t *testing.T) {
	cap, c := newStub(t, textReply(`{"findings":[]}`))

	var out map[string]any
	req := basicRequest()
	req.Effort = EffortHigh
	if err := c.Analyze(context.Background(), req, &out); err != nil {
		t.Fatalf("Analyze: %v", err)
	}

	if got := cap.body["model"]; got != Model {
		t.Errorf("model = %v, want %v", got, Model)
	}
	thinking, _ := cap.body["thinking"].(map[string]any)
	if thinking["type"] != "adaptive" {
		t.Errorf("thinking = %v, want type adaptive", cap.body["thinking"])
	}
	oc, _ := cap.body["output_config"].(map[string]any)
	if oc["effort"] != "high" {
		t.Errorf("output_config.effort = %v, want high", oc["effort"])
	}
	if _, ok := cap.body["budget_tokens"]; ok {
		t.Error("budget_tokens was sent; it is rejected with a 400 on this model")
	}
}

func TestAnalyzeSendsTheOutputSchema(t *testing.T) {
	cap, c := newStub(t, textReply(`{"findings":[]}`))

	var out map[string]any
	if err := c.Analyze(context.Background(), basicRequest(), &out); err != nil {
		t.Fatalf("Analyze: %v", err)
	}

	oc, _ := cap.body["output_config"].(map[string]any)
	format, _ := oc["format"].(map[string]any)
	if format["type"] != "json_schema" {
		t.Fatalf("output_config.format = %v, want type json_schema", oc["format"])
	}
	if _, ok := format["schema"].(map[string]any)["properties"]; !ok {
		t.Errorf("schema did not survive into the request: %v", format["schema"])
	}
}

func TestSystemPromptIsCacheable(t *testing.T) {
	// The review runs 48 times a day with an identical system prompt. Without
	// a cache breakpoint every run pays full price for the same tokens.
	cap, c := newStub(t, textReply(`{"findings":[]}`))

	var out map[string]any
	if err := c.Analyze(context.Background(), basicRequest(), &out); err != nil {
		t.Fatalf("Analyze: %v", err)
	}

	system, ok := cap.body["system"].([]any)
	if !ok || len(system) == 0 {
		t.Fatalf("system = %v, want a non-empty block array", cap.body["system"])
	}
	last, _ := system[len(system)-1].(map[string]any)
	if _, ok := last["cache_control"]; !ok {
		t.Errorf("last system block has no cache_control: %v", last)
	}
}

func TestRefusalIsReportedNotParsedAsFindings(t *testing.T) {
	// A refusal returns HTTP 200. Treating it as a normal reply would decode
	// into an empty result and silently report "no anomalies found".
	refusal, _ := json.Marshal(map[string]any{
		"id": "msg_2", "type": "message", "role": "assistant",
		"model":        "claude-opus-5",
		"content":      []any{},
		"stop_reason":  "refusal",
		"stop_details": map[string]any{"type": "refusal", "category": "cyber"},
		"usage":        map[string]any{"input_tokens": 10, "output_tokens": 0},
	})
	_, c := newStub(t, string(refusal))

	var out map[string]any
	err := c.Analyze(context.Background(), basicRequest(), &out)

	if err == nil {
		t.Fatal("got nil error for a refusal response, want an error")
	}
	if !strings.Contains(err.Error(), "refus") {
		t.Errorf("error %q does not mention the refusal", err)
	}
}

func TestNonJSONReplyIsReportedWithContext(t *testing.T) {
	_, c := newStub(t, textReply("I could not analyze those logs."))

	var out map[string]any
	err := c.Analyze(context.Background(), basicRequest(), &out)

	if err == nil {
		t.Fatal("got nil error decoding prose as JSON, want an error")
	}
	if !strings.Contains(err.Error(), "could not analyze") {
		t.Errorf("error %q does not include the reply that failed to parse", err)
	}
}
