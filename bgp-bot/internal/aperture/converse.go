package aperture

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/anthropics/anthropic-sdk-go"
)

// A Tool is one capability offered to the model. The schema is passed
// through verbatim, so it can come straight from an MCP server's
// tools/list without this package knowing anything about the tool.
type Tool struct {
	Name        string
	Description string
	InputSchema map[string]any
}

// A ToolSet advertises tools and executes the model's calls against them.
type ToolSet interface {
	Tools() []Tool
	// Call runs one tool. A returned error is reported to the model as a
	// failed tool result rather than aborting the conversation.
	Call(ctx context.Context, name string, args json.RawMessage) (string, error)
}

// DefaultMaxIterations caps the gather loop. The log backend rate-limits
// per caller with a refilling scan budget, so an unbounded loop can starve
// the next review cycle as well as this one.
const DefaultMaxIterations = 8

// Converse runs a bounded tool-use loop and then asks for a structured
// summary, decoding it into out.
//
// The two phases are deliberately separate requests. The gather phase
// advertises tools and sets no output schema; the report phase sets the
// schema and advertises no tools. Keeping them apart means tool use and
// forced output formatting never have to coexist on one request.
func (c *Client) Converse(ctx context.Context, req Request, tools ToolSet, out any) error {
	maxIter := req.MaxIterations
	if maxIter == 0 {
		maxIter = DefaultMaxIterations
	}

	msgs := []anthropic.MessageParam{
		anthropic.NewUserMessage(anthropic.NewTextBlock(req.User)),
	}

	// Phase one: let the model gather evidence.
	for i := 0; i < maxIter; i++ {
		resp, err := c.send(ctx, req, msgs, tools.Tools(), nil)
		if err != nil {
			return err
		}
		if err := checkRefusal(resp); err != nil {
			return err
		}

		if resp.StopReason != anthropic.StopReasonToolUse {
			// Done gathering. Always go through the report phase, even if
			// this reply happens to parse as JSON: only the report request
			// carries the schema, so only its output is actually validated
			// against it.
			msgs = append(msgs, resp.ToParam())
			return c.report(ctx, req, msgs, out)
		}

		msgs = append(msgs, resp.ToParam())
		results := c.runTools(ctx, tools, resp)
		if len(results) == 0 {
			return c.report(ctx, req, msgs, out)
		}
		// All tool results for one assistant turn go back in a single user
		// message; splitting them teaches the model to stop calling tools
		// in parallel.
		msgs = append(msgs, anthropic.NewUserMessage(results...))
	}

	return fmt.Errorf("aperture: gave up after %d tool-use iterations without a final answer", maxIter)
}

// runTools executes every tool_use block in resp.
func (c *Client) runTools(ctx context.Context, tools ToolSet, resp *anthropic.Message) []anthropic.ContentBlockParamUnion {
	var results []anthropic.ContentBlockParamUnion
	for _, block := range resp.Content {
		use, ok := block.AsAny().(anthropic.ToolUseBlock)
		if !ok {
			continue
		}
		output, err := tools.Call(ctx, use.Name, use.Input)
		if err != nil {
			// Reported to the model, not returned: one failed query (a
			// spent scan budget, a bad log ID) should let it adapt rather
			// than lose the whole review cycle.
			results = append(results, anthropic.NewToolResultBlock(use.ID, err.Error(), true))
			continue
		}
		results = append(results, anthropic.NewToolResultBlock(use.ID, output, false))
	}
	return results
}

// report is phase two: no tools, schema enforced.
func (c *Client) report(ctx context.Context, req Request, msgs []anthropic.MessageParam, out any) error {
	msgs = append(msgs, anthropic.NewUserMessage(anthropic.NewTextBlock(
		"Report your findings now, as JSON matching the required schema. "+
			"Base them only on evidence you gathered above. If you found nothing worth "+
			"reporting, return an empty list rather than inventing a finding.")))

	resp, err := c.send(ctx, req, msgs, nil, req.Schema)
	if err != nil {
		return err
	}
	if err := checkRefusal(resp); err != nil {
		return err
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

// send issues one Messages request. schema is applied only when non-nil,
// and tools only when non-empty.
func (c *Client) send(ctx context.Context, req Request, msgs []anthropic.MessageParam, tools []Tool, schema map[string]any) (*anthropic.Message, error) {
	effort := req.Effort
	if effort == "" {
		effort = EffortMedium
	}
	maxTokens := req.MaxTokens
	if maxTokens == 0 {
		maxTokens = defaultMaxTokens
	}

	adaptive := anthropic.ThinkingConfigAdaptiveParam{}
	params := anthropic.MessageNewParams{
		Model:     Model,
		MaxTokens: maxTokens,
		Thinking:  anthropic.ThinkingConfigParamUnion{OfAdaptive: &adaptive},
		System: []anthropic.TextBlockParam{{
			Text:         req.System,
			CacheControl: anthropic.NewCacheControlEphemeralParam(),
		}},
		OutputConfig: anthropic.OutputConfigParam{Effort: anthropic.OutputConfigEffort(effort)},
		Messages:     msgs,
	}
	if schema != nil {
		params.OutputConfig.Format = anthropic.JSONOutputFormatParam{Schema: schema}
	}
	for _, t := range tools {
		params.Tools = append(params.Tools, anthropic.ToolUnionParam{OfTool: &anthropic.ToolParam{
			Name:        t.Name,
			Description: anthropic.String(t.Description),
			InputSchema: anthropic.ToolInputSchemaParam{ExtraFields: t.InputSchema},
		}})
	}

	resp, err := c.api.Messages.New(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("aperture: %w", err)
	}
	return resp, nil
}

// checkRefusal turns a refusal stop reason into an error. A refusal is an
// HTTP 200 with no usable content, so without this the review would decode
// an empty result and post a false all-clear.
func checkRefusal(resp *anthropic.Message) error {
	if resp.StopReason != anthropic.StopReasonRefusal {
		return nil
	}
	return fmt.Errorf("aperture: model refused the request (category %q): %s",
		resp.StopDetails.Category, resp.StopDetails.Explanation)
}
