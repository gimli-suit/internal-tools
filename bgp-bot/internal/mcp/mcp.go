// Package mcp is a client for MCP servers speaking the Streamable HTTP
// transport, as implemented by corp's logzui-mcp and grafana-mcp.
//
// The client deliberately does not know any tool names. It discovers them
// with ListTools and proxies whatever the server offers, so a server-side
// change to the tool surface does not require a change here.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
)

// A Tool is one capability advertised by an MCP server.
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"inputSchema,omitempty"`
}

// protocolVersion is the MCP revision corp's servers implement
// (corp/cmd/logzui/mcp.go mcpInitialize).
const protocolVersion = "2025-03-26"

// A Client talks to one MCP server. It is safe for concurrent use.
type Client struct {
	baseURL string
	http    *http.Client

	mu      sync.Mutex
	session string // current Mcp-Session-Id, empty until initialized
}

// New returns a Client for the MCP server at baseURL. If hc is nil,
// http.DefaultClient is used.
func New(baseURL string, hc *http.Client) *Client {
	if hc == nil {
		hc = http.DefaultClient
	}
	return &Client{baseURL: baseURL, http: hc}
}

type jsonRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *jsonRPCError) Error() string {
	return fmt.Sprintf("mcp: server error %d: %s", e.Code, e.Message)
}

type jsonRPCResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *jsonRPCError   `json:"error"`
}

// errSessionExpired is returned internally when the server reports that the
// session is unknown, which the MCP spec signals with a 404.
var errSessionExpired = fmt.Errorf("mcp: session expired")

// do sends one JSON-RPC request. It returns errSessionExpired on a 404 so
// callers can decide whether re-initializing is appropriate.
func (c *Client) do(ctx context.Context, session, method string, params any) (json.RawMessage, http.Header, error) {
	body, err := json.Marshal(jsonRPCRequest{JSONRPC: "2.0", ID: 1, Method: method, Params: params})
	if err != nil {
		return nil, nil, fmt.Errorf("mcp: encoding %s request: %w", method, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL, bytes.NewReader(body))
	if err != nil {
		return nil, nil, fmt.Errorf("mcp: building %s request: %w", method, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("mcp: %s: %w", method, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, nil, errSessionExpired
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<12))
		return nil, nil, fmt.Errorf("mcp: %s returned %s: %s", method, resp.Status, bytes.TrimSpace(msg))
	}

	var rpc jsonRPCResponse
	if err := json.NewDecoder(resp.Body).Decode(&rpc); err != nil {
		return nil, nil, fmt.Errorf("mcp: decoding %s response: %w", method, err)
	}
	if rpc.Error != nil {
		return nil, nil, rpc.Error
	}
	return rpc.Result, resp.Header, nil
}

// sessionID returns the current session, initializing one if needed.
func (c *Client) sessionID(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session != "" {
		return c.session, nil
	}
	return c.initLocked(ctx)
}

// refreshSession discards stale and establishes a new session. Taking the
// old value lets concurrent callers that already raced ahead reuse the
// replacement instead of each initializing their own.
func (c *Client) refreshSession(ctx context.Context, stale string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session != "" && c.session != stale {
		return c.session, nil
	}
	c.session = ""
	return c.initLocked(ctx)
}

// initLocked performs the initialize handshake. c.mu must be held.
func (c *Client) initLocked(ctx context.Context) (string, error) {
	_, hdr, err := c.do(ctx, "", "initialize", map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "bgp-bot", "version": "0.1.0"},
	})
	if err != nil {
		return "", err
	}
	c.session = hdr.Get("Mcp-Session-Id")
	return c.session, nil
}

// ListTools returns the tools the server advertises.
func (c *Client) ListTools(ctx context.Context) ([]Tool, error) {
	session, err := c.sessionID(ctx)
	if err != nil {
		return nil, err
	}
	raw, _, err := c.do(ctx, session, "tools/list", nil)
	if err != nil {
		return nil, err
	}
	var result struct {
		Tools []Tool `json:"tools"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("mcp: decoding tools/list result: %w", err)
	}
	return result.Tools, nil
}

// CallTool invokes a tool and returns its raw result.
//
// If the server reports the session has expired, the client re-initializes
// and retries once. Sessions are short-lived — logzui-mcp expires them after
// 90 seconds — and an agent loop routinely idles longer than that while the
// model is thinking, so a bare failure here would lose whole review cycles.
// The retry is deliberately capped at one so a server rejecting every
// session produces an error rather than an initialize loop.
func (c *Client) CallTool(ctx context.Context, name string, args map[string]any) (json.RawMessage, error) {
	session, err := c.sessionID(ctx)
	if err != nil {
		return nil, err
	}

	params := map[string]any{"name": name}
	if args != nil {
		params["arguments"] = args
	}

	raw, _, err := c.do(ctx, session, "tools/call", params)
	if err == errSessionExpired {
		session, err = c.refreshSession(ctx, session)
		if err != nil {
			return nil, err
		}
		raw, _, err = c.do(ctx, session, "tools/call", params)
	}
	if err != nil {
		if err == errSessionExpired {
			return nil, fmt.Errorf("mcp: %s: session rejected even after re-initializing", name)
		}
		return nil, err
	}
	return raw, nil
}
