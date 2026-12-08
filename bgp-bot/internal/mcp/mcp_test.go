package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeServer is a minimal MCP Streamable HTTP server, modelled on the one in
// corp/cmd/logzui/mcp.go: initialize mints a session ID the client must echo
// in Mcp-Session-Id, and an unknown session is a 404 meaning "re-initialize".
type fakeServer struct {
	mu sync.Mutex

	validSession string // the only session ID currently accepted
	nextSession  string // handed out by the next initialize
	initCount    int
	callCount    int
	lastMethod   string
	lastToolName string
	lastToolArgs map[string]any
	lastSessHdr  string

	tools      []Tool
	toolResult any
	toolErr    *rpcError

	// rejectAll makes every tools/call 404 regardless of the session the
	// client presents, including one just minted by initialize.
	rejectAll bool
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (f *fakeServer) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()

		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		f.lastMethod = req.Method
		f.lastSessHdr = r.Header.Get("Mcp-Session-Id")

		write := func(result any) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": json.RawMessage(req.ID), "result": result,
			})
		}

		switch req.Method {
		case "initialize":
			f.initCount++
			f.validSession = f.nextSession
			w.Header().Set("Mcp-Session-Id", f.validSession)
			write(map[string]any{
				"protocolVersion": "2025-03-26",
				"serverInfo":      map[string]any{"name": "fake", "version": "1"},
			})
		case "tools/list":
			write(map[string]any{"tools": f.tools})
		case "tools/call":
			if f.rejectAll || f.lastSessHdr != f.validSession {
				http.Error(w, "unknown or expired session", http.StatusNotFound)
				return
			}
			f.callCount++
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			json.Unmarshal(req.Params, &p)
			f.lastToolName, f.lastToolArgs = p.Name, p.Arguments

			if f.toolErr != nil {
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": json.RawMessage(req.ID), "error": f.toolErr,
				})
				return
			}
			write(f.toolResult)
		default:
			http.Error(w, "method not found", http.StatusBadRequest)
		}
	}
}

func newFake(t *testing.T) (*fakeServer, *Client) {
	t.Helper()
	f := &fakeServer{nextSession: "sess-1"}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	return f, New(srv.URL, srv.Client())
}

func TestCallToolInitializesOnceAndReusesTheSession(t *testing.T) {
	f, c := newFake(t)
	f.toolResult = map[string]any{"content": []any{}}

	for i := 0; i < 3; i++ {
		if _, err := c.CallTool(context.Background(), "query_logs", map[string]any{"log_id": "abacus"}); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.initCount != 1 {
		t.Errorf("initialize called %d times, want 1 (session should be reused)", f.initCount)
	}
	if f.callCount != 3 {
		t.Errorf("tools/call reached the server %d times, want 3", f.callCount)
	}
	if f.lastSessHdr != "sess-1" {
		t.Errorf("Mcp-Session-Id = %q, want sess-1", f.lastSessHdr)
	}
}

func TestCallToolPassesNameAndArguments(t *testing.T) {
	f, c := newFake(t)
	f.toolResult = map[string]any{"content": []any{}}

	args := map[string]any{"log_id": "abacus", "match": "ERROR", "limit": float64(500)}
	if _, err := c.CallTool(context.Background(), "query_logs", args); err != nil {
		t.Fatalf("CallTool: %v", err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lastToolName != "query_logs" {
		t.Errorf("tool name = %q, want query_logs", f.lastToolName)
	}
	for k, want := range args {
		if got := f.lastToolArgs[k]; got != want {
			t.Errorf("argument %q = %v, want %v", k, got, want)
		}
	}
}

func TestExpiredSessionIsRecoveredTransparently(t *testing.T) {
	// logzui-mcp expires sessions after 90s, which an agent loop routinely
	// exceeds while the model is thinking. A review cycle must not fail
	// because of it.
	f, c := newFake(t)
	f.toolResult = map[string]any{"content": []any{}}

	if _, err := c.CallTool(context.Background(), "list_services", nil); err != nil {
		t.Fatalf("first call: %v", err)
	}

	f.mu.Lock()
	f.validSession = "" // server forgot it; next call gets a 404
	f.nextSession = "sess-2"
	f.mu.Unlock()

	if _, err := c.CallTool(context.Background(), "list_services", nil); err != nil {
		t.Fatalf("call after session expiry should have recovered, got: %v", err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.initCount != 2 {
		t.Errorf("initialize called %d times, want 2 (one re-initialize)", f.initCount)
	}
	if f.lastSessHdr != "sess-2" {
		t.Errorf("Mcp-Session-Id = %q, want the refreshed sess-2", f.lastSessHdr)
	}
}

func TestExpiredSessionIsRetriedOnlyOnce(t *testing.T) {
	// A server that 404s every call must surface an error rather than send
	// the bot into an initialize/retry loop.
	f, c := newFake(t)
	f.toolResult = map[string]any{"content": []any{}}
	f.mu.Lock()
	f.rejectAll = true
	f.mu.Unlock()

	_, err := c.CallTool(context.Background(), "list_services", nil)

	if err == nil {
		t.Fatal("got nil error from a server that always 404s, want an error")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.initCount > 2 {
		t.Errorf("initialize called %d times, want at most 2 (no retry loop)", f.initCount)
	}
}

func TestListToolsReturnsServerTools(t *testing.T) {
	f, c := newFake(t)
	f.tools = []Tool{
		{Name: "query_logs", Description: "Queries log entries."},
		{Name: "list_services", Description: "Lists known log services."},
	}

	tools, err := c.ListTools(context.Background())
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}

	if len(tools) != 2 {
		t.Fatalf("got %d tools, want 2", len(tools))
	}
	if tools[0].Name != "query_logs" || tools[1].Name != "list_services" {
		t.Errorf("got tools %q and %q, want query_logs and list_services", tools[0].Name, tools[1].Name)
	}
}

func TestJSONRPCErrorBecomesGoError(t *testing.T) {
	f, c := newFake(t)
	f.toolErr = &rpcError{Code: -32602, Message: "invalid params: log_id is required"}

	_, err := c.CallTool(context.Background(), "query_logs", nil)

	if err == nil {
		t.Fatal("got nil error for a JSON-RPC error response")
	}
	if !strings.Contains(err.Error(), "log_id is required") {
		t.Errorf("error %q does not carry the server's message", err)
	}
}
