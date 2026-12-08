package aperture

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// scriptedServer replies with a queued sequence of Messages API responses and
// records every request body it saw.
type scriptedServer struct {
	mu       sync.Mutex
	queue    []string
	reqs     []map[string]any
	fallback string
}

func (s *scriptedServer) next() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 {
		return s.fallback
	}
	r := s.queue[0]
	s.queue = s.queue[1:]
	return r
}

func (s *scriptedServer) requests() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]map[string]any(nil), s.reqs...)
}

func newScripted(t *testing.T, replies ...string) (*scriptedServer, *Client) {
	t.Helper()
	s := &scriptedServer{queue: replies, fallback: textReply(`{"findings":[]}`)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		s.mu.Lock()
		s.reqs = append(s.reqs, body)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(s.next()))
	}))
	t.Cleanup(srv.Close)
	return s, New(srv.URL, srv.Client())
}

// toolUseReply is a response asking to call one tool.
func toolUseReply(id, name string, input map[string]any) string {
	b, _ := json.Marshal(map[string]any{
		"id": "msg_t", "type": "message", "role": "assistant",
		"model": "claude-opus-5",
		"content": []any{map[string]any{
			"type": "tool_use", "id": id, "name": name, "input": input,
		}},
		"stop_reason": "tool_use",
		"usage":       map[string]any{"input_tokens": 10, "output_tokens": 5},
	})
	return string(b)
}

// recordingTools is a ToolSet that logs calls and returns canned output.
type recordingTools struct {
	mu     sync.Mutex
	tools  []Tool
	calls  []string
	result string
	err    error
}

func (r *recordingTools) Tools() []Tool { return r.tools }

func (r *recordingTools) Call(ctx context.Context, name string, args json.RawMessage) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, fmt.Sprintf("%s(%s)", name, string(args)))
	return r.result, r.err
}

func (r *recordingTools) callLog() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

func sampleTools() *recordingTools {
	return &recordingTools{
		tools: []Tool{{
			Name:        "query_logs",
			Description: "Queries log entries.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"log_id": map[string]any{"type": "string"}},
				"required":   []any{"log_id"},
			},
		}},
		result: `{"entries":[{"message":"stripe webhook timeout"}]}`,
	}
}

func TestConverseExecutesRequestedToolAndFeedsResultBack(t *testing.T) {
	s, c := newScripted(t,
		toolUseReply("tu_1", "query_logs", map[string]any{"log_id": "abacus"}),
		textReply("I have what I need."),                                // ends the gather phase
		textReply(`{"findings":[{"title":"Stripe webhook timeouts"}]}`), // report phase
	)
	tools := sampleTools()

	var out struct {
		Findings []struct {
			Title string `json:"title"`
		} `json:"findings"`
	}
	if err := c.Converse(context.Background(), basicRequest(), tools, &out); err != nil {
		t.Fatalf("Converse: %v", err)
	}

	calls := tools.callLog()
	if len(calls) != 1 || !strings.Contains(calls[0], "query_logs") || !strings.Contains(calls[0], "abacus") {
		t.Errorf("tool calls = %v, want one query_logs call for abacus", calls)
	}
	if len(out.Findings) != 1 {
		t.Fatalf("got %d findings, want 1", len(out.Findings))
	}

	// The tool's output must reach the model, or it is reasoning from nothing.
	reqs := s.requests()
	if len(reqs) < 2 {
		t.Fatalf("made %d requests, want at least 2", len(reqs))
	}
	if !strings.Contains(fmt.Sprint(reqs[1]["messages"]), "stripe webhook timeout") {
		t.Errorf("tool result did not reach the model: %v", reqs[1]["messages"])
	}
}

func TestGatherPhaseAdvertisesToolsAndReportPhaseDoesNot(t *testing.T) {
	// Tool use and a forced output schema are kept on separate requests so
	// the two features never have to coexist.
	s, c := newScripted(t,
		toolUseReply("tu_1", "query_logs", map[string]any{"log_id": "abacus"}),
		textReply(`{"findings":[]}`),
	)

	var out map[string]any
	if err := c.Converse(context.Background(), basicRequest(), sampleTools(), &out); err != nil {
		t.Fatalf("Converse: %v", err)
	}

	reqs := s.requests()
	first, last := reqs[0], reqs[len(reqs)-1]

	if _, ok := first["tools"]; !ok {
		t.Error("gather request advertised no tools")
	}
	if oc, _ := first["output_config"].(map[string]any); oc["format"] != nil {
		t.Error("gather request carried an output schema; it should only be on the report request")
	}
	if _, ok := last["tools"]; ok {
		t.Error("report request advertised tools; it should not")
	}
	if oc, _ := last["output_config"].(map[string]any); oc["format"] == nil {
		t.Error("report request carried no output schema")
	}
}

func TestToolFailureIsReportedToTheModelNotFatal(t *testing.T) {
	// A single failed query should let the model adapt, not abort the cycle.
	s, c := newScripted(t,
		toolUseReply("tu_1", "query_logs", map[string]any{"log_id": "nope"}),
		textReply(`{"findings":[]}`),
	)
	tools := sampleTools()
	tools.err = fmt.Errorf("scan budget exhausted")

	var out map[string]any
	if err := c.Converse(context.Background(), basicRequest(), tools, &out); err != nil {
		t.Fatalf("Converse should not fail on a tool error, got: %v", err)
	}

	reqs := s.requests()
	if !strings.Contains(fmt.Sprint(reqs[1]["messages"]), "scan budget exhausted") {
		t.Errorf("tool error was not surfaced to the model: %v", reqs[1]["messages"])
	}
}

func TestConverseStopsAtTheIterationCap(t *testing.T) {
	// A model that keeps calling tools must not loop forever against a
	// rate-limited log backend.
	loop := toolUseReply("tu_x", "query_logs", map[string]any{"log_id": "abacus"})
	s, c := newScripted(t, loop, loop, loop, loop, loop, loop, loop, loop, loop, loop, loop, loop)
	s.fallback = loop

	req := basicRequest()
	req.MaxIterations = 3

	var out map[string]any
	err := c.Converse(context.Background(), req, sampleTools(), &out)

	if err == nil {
		t.Fatal("got nil error from a model that never stops calling tools")
	}
	if !strings.Contains(err.Error(), "iteration") {
		t.Errorf("error %q does not explain that the cap was hit", err)
	}
}

func TestConverseWithNoToolCallsStillProducesStructuredOutput(t *testing.T) {
	_, c := newScripted(t,
		textReply("Nothing stood out."),                           // gather phase ends immediately
		textReply(`{"findings":[{"title":"nothing to report"}]}`), // report phase
	)

	var out struct {
		Findings []struct {
			Title string `json:"title"`
		} `json:"findings"`
	}
	if err := c.Converse(context.Background(), basicRequest(), sampleTools(), &out); err != nil {
		t.Fatalf("Converse: %v", err)
	}

	if len(out.Findings) != 1 || out.Findings[0].Title != "nothing to report" {
		t.Errorf("got %+v, want the single finding", out.Findings)
	}
}
