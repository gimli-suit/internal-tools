// Package tools exposes a set of MCP servers to the model as one tool
// surface, satisfying aperture.ToolSet.
//
// No tool names are hardcoded anywhere: the set is whatever the servers
// advertise at discovery time. That is what lets the bot pick up new
// capabilities — or a change in grafana-mcp's --enabled-tools — without a
// code change.
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/bgp-bot/internal/aperture"
	"github.com/bgp-bot/internal/mcp"
)

// nameSeparator joins a server name to a tool name. Two MCP servers can
// legitimately offer the same tool name, so every tool is namespaced by the
// server it came from and the prefix is stripped again before the call.
const nameSeparator = "__"

// A ToolSet presents every reachable server's tools as one list.
type ToolSet struct {
	servers map[string]*mcp.Client

	tools       []aperture.Tool
	owner       map[string]string // namespaced tool name -> server name
	unavailable []string
}

// New returns a ToolSet over the given servers, keyed by the name used to
// namespace their tools.
func New(servers map[string]*mcp.Client) *ToolSet {
	return &ToolSet{servers: servers, owner: map[string]string{}}
}

// Discover asks every server what it offers.
//
// A server that cannot be reached is recorded in Unavailable and skipped: a
// review of logs alone is worth more than no review because the dashboard
// server happened to be down. It is an error only when nothing at all is
// reachable, because then the model would be asked to review no evidence
// and would truthfully report no problems.
func (t *ToolSet) Discover(ctx context.Context) error {
	t.tools = nil
	t.owner = map[string]string{}
	t.unavailable = nil

	// Sorted so the advertised tool list — part of the cached prompt prefix
	// — is byte-identical between cycles that changed nothing.
	names := make([]string, 0, len(t.servers))
	for name := range t.servers {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, server := range names {
		discovered, err := t.servers[server].ListTools(ctx)
		if err != nil {
			t.unavailable = append(t.unavailable, fmt.Sprintf("%s: %v", server, err))
			continue
		}
		for _, d := range discovered {
			full := server + nameSeparator + d.Name
			t.tools = append(t.tools, aperture.Tool{
				Name:        full,
				Description: d.Description,
				InputSchema: d.InputSchema,
			})
			t.owner[full] = server
		}
	}

	sort.Slice(t.tools, func(i, j int) bool { return t.tools[i].Name < t.tools[j].Name })

	if len(t.tools) == 0 {
		return fmt.Errorf("tools: no MCP server was reachable: %s", strings.Join(t.unavailable, "; "))
	}
	return nil
}

// Tools implements aperture.ToolSet.
func (t *ToolSet) Tools() []aperture.Tool { return t.tools }

// Unavailable lists the servers that failed discovery, so a caller can say
// so in its report rather than silently reviewing less than it claims to.
func (t *ToolSet) Unavailable() []string { return t.unavailable }

// Call implements aperture.ToolSet, routing to the server that advertised
// the tool.
func (t *ToolSet) Call(ctx context.Context, name string, args json.RawMessage) (string, error) {
	server, ok := t.owner[name]
	if !ok {
		return "", fmt.Errorf("tools: no server advertised a tool named %q", name)
	}

	var parsed map[string]any
	if len(args) > 0 {
		if err := json.Unmarshal(args, &parsed); err != nil {
			return "", fmt.Errorf("tools: %s: decoding arguments: %w", name, err)
		}
	}

	bare := strings.TrimPrefix(name, server+nameSeparator)
	raw, err := t.servers[server].CallTool(ctx, bare, parsed)
	if err != nil {
		return "", fmt.Errorf("tools: %s: %w", name, err)
	}
	return string(raw), nil
}
