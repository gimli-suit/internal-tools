package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/bgp-bot/internal/mcp"
)

// stubMCP is a minimal MCP server exposing a fixed tool list.
type stubMCP struct {
	mu        sync.Mutex
	tools     []map[string]any
	lastCall  string
	lastArgs  map[string]any
	callReply string
	failList  bool
	failCall  bool
}

func (s *stubMCP) start(t *testing.T) *mcp.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()

		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		json.NewDecoder(r.Body).Decode(&req)

		reply := func(result any) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": json.RawMessage(req.ID), "result": result,
			})
		}

		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "s1")
			reply(map[string]any{"protocolVersion": "2025-03-26"})
		case "tools/list":
			if s.failList {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			reply(map[string]any{"tools": s.tools})
		case "tools/call":
			if s.failCall {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			s.lastCall, s.lastArgs = req.Params.Name, req.Params.Arguments
			reply(map[string]any{"content": []any{map[string]any{"type": "text", "text": s.callReply}}})
		}
	}))
	t.Cleanup(srv.Close)
	return mcp.New(srv.URL, srv.Client())
}

func (s *stubMCP) seen() (string, map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastCall, s.lastArgs
}

func tool(name string) map[string]any {
	return map[string]any{
		"name": name, "description": "does " + name,
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
	}
}

func TestToolsAreNamespacedByServer(t *testing.T) {
	// Two MCP servers can legitimately expose the same tool name. Without a
	// namespace the model's call would be ambiguous and silently hit
	// whichever server happened to register first.
	grafana := &stubMCP{tools: []map[string]any{tool("query")}}
	logz := &stubMCP{tools: []map[string]any{tool("query")}}

	ts := New(map[string]*mcp.Client{"grafana": grafana.start(t), "logz": logz.start(t)})
	if err := ts.Discover(context.Background()); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	var names []string
	for _, tl := range ts.Tools() {
		names = append(names, tl.Name)
	}
	if len(names) != 2 {
		t.Fatalf("got tools %v, want 2", names)
	}
	for _, want := range []string{"grafana__query", "logz__query"} {
		if !containsString(names, want) {
			t.Errorf("tools %v missing %q", names, want)
		}
	}
}

func TestCallRoutesToTheRightServerAndStripsThePrefix(t *testing.T) {
	grafana := &stubMCP{tools: []map[string]any{tool("query")}, callReply: "from grafana"}
	logz := &stubMCP{tools: []map[string]any{tool("query")}, callReply: "from logz"}

	ts := New(map[string]*mcp.Client{"grafana": grafana.start(t), "logz": logz.start(t)})
	if err := ts.Discover(context.Background()); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	out, err := ts.Call(context.Background(), "logz__query", json.RawMessage(`{"log_id":"abacus"}`))
	if err != nil {
		t.Fatalf("Call: %v", err)
	}

	if !strings.Contains(out, "from logz") {
		t.Errorf("output %q did not come from the logz server", out)
	}
	// The server must receive its own unprefixed tool name.
	name, args := logz.seen()
	if name != "query" {
		t.Errorf("server saw tool name %q, want the prefix stripped to query", name)
	}
	if args["log_id"] != "abacus" {
		t.Errorf("server saw args %v, want log_id=abacus", args)
	}
	if gname, _ := grafana.seen(); gname != "" {
		t.Errorf("grafana server was called with %q; the call should have routed to logz only", gname)
	}
}

func TestCallOnUnknownToolIsAnError(t *testing.T) {
	s := &stubMCP{tools: []map[string]any{tool("query")}}
	ts := New(map[string]*mcp.Client{"logz": s.start(t)})
	if err := ts.Discover(context.Background()); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	_, err := ts.Call(context.Background(), "logz__invented", nil)

	if err == nil {
		t.Fatal("got nil error calling a tool the server never advertised")
	}
	if !strings.Contains(err.Error(), "invented") {
		t.Errorf("error %q does not name the tool", err)
	}
}

func TestOneUnreachableServerDoesNotSinkTheReview(t *testing.T) {
	// If the dashboard server is down, reviewing logs alone still beats
	// skipping the cycle entirely.
	up := &stubMCP{tools: []map[string]any{tool("query_logs")}}
	down := &stubMCP{failList: true}

	ts := New(map[string]*mcp.Client{"logz": up.start(t), "grafana": down.start(t)})
	err := ts.Discover(context.Background())

	if err != nil {
		t.Fatalf("Discover should tolerate one failed server, got: %v", err)
	}
	if len(ts.Tools()) != 1 {
		t.Errorf("got %d tools, want the 1 from the reachable server", len(ts.Tools()))
	}
	if len(ts.Unavailable()) != 1 || !strings.Contains(ts.Unavailable()[0], "grafana") {
		t.Errorf("Unavailable() = %v, want it to name grafana so the caller can say so", ts.Unavailable())
	}
}

func TestAllServersUnreachableIsAnError(t *testing.T) {
	// With no tools at all the model would be asked to review nothing and
	// would cheerfully report no problems.
	a := &stubMCP{failList: true}
	b := &stubMCP{failList: true}

	ts := New(map[string]*mcp.Client{"logz": a.start(t), "grafana": b.start(t)})
	err := ts.Discover(context.Background())

	if err == nil {
		t.Fatal("got nil error with every server unreachable")
	}
}

func TestDiscoverIsStableAcrossCalls(t *testing.T) {
	// Tool order feeds the prompt prefix; reshuffling it between cycles
	// would invalidate the prompt cache every run.
	a := &stubMCP{tools: []map[string]any{tool("b"), tool("a")}}
	c := &stubMCP{tools: []map[string]any{tool("d"), tool("c")}}

	ts := New(map[string]*mcp.Client{"srv2": c.start(t), "srv1": a.start(t)})
	if err := ts.Discover(context.Background()); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	first := toolNames(ts)
	for i := 0; i < 5; i++ {
		if got := toolNames(ts); !equalStrings(got, first) {
			t.Fatalf("tool order changed between calls: %v then %v", first, got)
		}
	}
	if !sortedStrings(first) {
		t.Errorf("tool order %v is not deterministic (sorted)", first)
	}
}

func toolNames(ts *ToolSet) []string {
	var names []string
	for _, t := range ts.Tools() {
		names = append(names, t.Name)
	}
	return names
}

func containsString(hay []string, needle string) bool {
	for _, h := range hay {
		if h == needle {
			return true
		}
	}
	return false
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func sortedStrings(s []string) bool {
	for i := 1; i < len(s); i++ {
		if s[i-1] > s[i] {
			return false
		}
	}
	return true
}
