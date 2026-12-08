// Package aperture talks to Tailscale's internal AI gateway at
// ai.corp.ts.net.
//
// Aperture speaks the Anthropic Messages API, so this wraps the official SDK
// with a base URL override. It authenticates by tailnet identity rather than
// by key — corp's workstation configs send a literal "-" as the API key — so
// the bot needs an ACL grant to tag:aperture-internal, not a secret.
package aperture

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

// Model is the model every review runs against.
const Model = "claude-opus-5"

// placeholderAPIKey is what corp's clients send: Aperture ignores it and
// authenticates the caller by tailnet whois. See
// corp/cmd/workstations/configs/{claude-settings-aperture.json,opencode.json}.
const placeholderAPIKey = "-"

// Effort levels, in increasing order of thoroughness and cost.
const (
	EffortLow    = "low"
	EffortMedium = "medium"
	EffortHigh   = "high"
	EffortXHigh  = "xhigh"
	EffortMax    = "max"
)

// defaultMaxTokens is deliberately generous. Truncating a review mid-finding
// costs a whole cycle and a retry.
const defaultMaxTokens = 16000

// A Request is one structured analysis.
type Request struct {
	// System is the stable instruction prefix. It is sent with a cache
	// breakpoint, so keep volatile content out of it.
	System string
	// User is the cycle's volatile content: the logs and metrics to review.
	User string
	// Schema is the JSON Schema the reply must conform to.
	Schema map[string]any
	// Effort tunes thinking depth. Defaults to EffortMedium.
	Effort string
	// MaxTokens defaults to defaultMaxTokens.
	MaxTokens int64
	// MaxIterations caps the gather loop. Defaults to DefaultMaxIterations.
	MaxIterations int
}

// A Client calls Aperture.
type Client struct {
	api anthropic.Client
}

// New returns a Client for the Aperture instance at baseURL. If hc is nil the
// SDK's default HTTP client is used.
func New(baseURL string, hc *http.Client) *Client {
	opts := []option.RequestOption{
		option.WithBaseURL(baseURL),
		option.WithAPIKey(placeholderAPIKey),
	}
	if hc != nil {
		opts = append(opts, option.WithHTTPClient(hc))
	}
	return &Client{api: anthropic.NewClient(opts...)}
}

// Analyze sends one request and decodes the model's JSON reply into out.
func (c *Client) Analyze(ctx context.Context, req Request, out any) error {
	effort := req.Effort
	if effort == "" {
		effort = EffortMedium
	}
	maxTokens := req.MaxTokens
	if maxTokens == 0 {
		maxTokens = defaultMaxTokens
	}

	adaptive := anthropic.ThinkingConfigAdaptiveParam{}
	resp, err := c.api.Messages.New(ctx, anthropic.MessageNewParams{
		Model:     Model,
		MaxTokens: maxTokens,
		Thinking:  anthropic.ThinkingConfigParamUnion{OfAdaptive: &adaptive},
		// The system prompt is identical across the 48 review cycles a day,
		// so it carries the cache breakpoint; the volatile window data goes
		// in the user turn, after it.
		System: []anthropic.TextBlockParam{{
			Text:         req.System,
			CacheControl: anthropic.NewCacheControlEphemeralParam(),
		}},
		OutputConfig: anthropic.OutputConfigParam{
			Effort: anthropic.OutputConfigEffort(effort),
			Format: anthropic.JSONOutputFormatParam{Schema: req.Schema},
		},
		Messages: []anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock(req.User)),
		},
	})
	if err != nil {
		return fmt.Errorf("aperture: %w", err)
	}

	// A refusal is an HTTP 200 with no usable content. Decoding it as a
	// normal reply would yield an empty result, which the review would
	// report as "no anomalies found" — a silent false all-clear.
	if resp.StopReason == anthropic.StopReasonRefusal {
		return fmt.Errorf("aperture: model refused the request (category %q): %s",
			resp.StopDetails.Category, resp.StopDetails.Explanation)
	}

	text := replyText(resp)
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("aperture: model returned no text (stop reason %q)", resp.StopReason)
	}
	if err := json.Unmarshal([]byte(text), out); err != nil {
		return fmt.Errorf("aperture: decoding reply as JSON: %w; reply was: %s", err, truncate(text, 512))
	}
	return nil
}

// replyText concatenates the text blocks of a response, skipping thinking
// blocks.
func replyText(resp *anthropic.Message) string {
	var b strings.Builder
	for _, block := range resp.Content {
		if t, ok := block.AsAny().(anthropic.TextBlock); ok {
			b.WriteString(t.Text)
		}
	}
	return b.String()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
