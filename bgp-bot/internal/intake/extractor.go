package intake

import (
	"context"
	"fmt"

	"github.com/bgp-bot/internal/aperture"
	"github.com/bgp-bot/internal/config"
)

// An Analyzer runs one structured model call. *aperture.Client satisfies
// it. Extraction needs no tools — everything it works from is in the
// conversation — so this is the single-shot path rather than the agent
// loop the health review uses.
type Analyzer interface {
	Analyze(ctx context.Context, req aperture.Request, out any) error
}

// A ModelExtractor turns a Slack thread into a draft support request.
type ModelExtractor struct {
	LLM Analyzer
	// Effort defaults to low: this is structured extraction from a short
	// conversation, not analysis.
	Effort string
}

// NewExtractor returns a ModelExtractor backed by llm.
func NewExtractor(llm Analyzer) *ModelExtractor {
	return &ModelExtractor{LLM: llm, Effort: aperture.EffortLow}
}

// Extract reads the conversation and returns a normalised draft.
func (e *ModelExtractor) Extract(ctx context.Context, team config.Team, conversation string) (Draft, error) {
	var draft Draft
	err := e.LLM.Analyze(ctx, aperture.Request{
		System: ExtractSystemPrompt,
		User: fmt.Sprintf("Slack conversation in the %s team's request channel.\n"+
			"Turns are separated by `---`, oldest first.\n\n%s", team.Name, conversation),
		Schema: DraftSchema,
		Effort: e.Effort,
	}, &draft)
	if err != nil {
		// Never a blank draft on failure: that is indistinguishable from
		// "the requester supplied nothing", and the bot would go on to ask
		// for fields it never actually looked for.
		return Draft{}, fmt.Errorf("intake: extracting support request: %w", err)
	}

	draft.Normalize()
	return draft, nil
}

// DraftSchema constrains the model's answer. The dropdowns are enums of
// the exact template options, so the API rejects anything else before
// normalisation has to repair it.
var DraftSchema = map[string]any{
	"type":                 "object",
	"additionalProperties": false,
	"required": []string{"not_a_request", "wants_issue", "title", "severity",
		"priority", "customer_name", "tailnet_id", "description"},
	"properties": map[string]any{
		"wants_issue": map[string]any{
			"type": "string", "enum": WantsOptions,
			"description": "What the conversation says about whether the author wants an issue opened. " +
				"\"yes\" if they have agreed to one, \"no\" if they have declined, " +
				"\"unstated\" if nobody has said either way yet. " +
				"Judge this from the whole exchange, including the bot's own question.",
		},
		"not_a_request": map[string]any{
			"type": "boolean",
			"description": "True when this conversation is not asking the billing team for anything — " +
				"a reaction, a thank-you, an aside, or chatter between colleagues. " +
				"When true, every other field is ignored.",
		},
		"title": map[string]any{
			"type":        "string",
			"description": "A short, specific issue title. No ticket prefixes, no 'Support request:'.",
		},
		"severity": map[string]any{
			"type": "string", "enum": SeverityOptions,
			"description": "Customer impact. Prefer the lower option when unsure.",
		},
		"priority": map[string]any{
			"type": "string", "enum": PriorityOptions,
			"description": "How soon a response is needed. Prefer the lower option when unsure.",
		},
		"customer_name": map[string]any{
			"type": "string",
			"description": "The affected customer, exactly as named in the conversation. " +
				"Empty string if it is not stated. Never guess, never write a placeholder.",
		},
		"tailnet_id": map[string]any{
			"type": "string",
			"description": "The affected tailnet, exactly as given in the conversation. " +
				"Empty string if it is not stated. Never guess, never write a placeholder.",
		},
		"description": map[string]any{
			"type": "string",
			"description": "What is happening, what was expected, and any steps to reproduce, " +
				"drawn only from the conversation.",
		},
	},
}

// ExtractSystemPrompt is the stable instruction prefix, identical for
// every request so it stays cached. The conversation goes in the user
// turn.
const ExtractSystemPrompt = `You convert a Slack message into a support request for a billing team's issue tracker.

You are filling in a form on someone's behalf. You are not solving their problem, not replying to them, and not judging whether the request is reasonable. Read what they wrote and fill in the fields.

## Never invent the customer name or tailnet ID

These two identify who is affected, and someone will act on them. If the conversation does not state a value, return an **empty string**.

Do not guess from context. Do not infer a tailnet from an email domain. Do not write "unknown", "N/A", "none", "not provided", "TBD", or any other placeholder — a placeholder is treated as a real answer and would file an incorrect issue. An empty string is the correct, useful answer: it tells the bot to go and ask.

Returning empty is not a failure. It is the right outcome for most messages, because people rarely include these details unprompted.

## Severity and priority

Choose from the options given. Both default low and both are confirmed by a human during triage, so you do not need to get them exactly right — you need to avoid overstating.

- Sev1 and P0 mean customers are blocked or being charged incorrectly at scale, right now. Do not choose them because a message sounds urgent or uses words like "ASAP" or "critical". Choose them only when the conversation describes that level of impact.
- When a message is a question rather than a failure report, it is usually Sev4/P3.
- When you are unsure, pick the lower option. A human raises it in seconds; an inflated one wastes someone's day.

## Description

Summarise what is happening, what was expected, and any reproduction steps — using only what the conversation says. Do not add diagnosis, speculation about cause, or suggested fixes. If the message is one line, the description is one line.

## Whether they want an issue opened

The bot asks before opening anything, so "wants_issue" reports what the
conversation says about that:

- "unstated" — nobody has raised it yet. This is the right answer for a
  first message, before the bot has asked.
- "yes" — the author has agreed. Any clear affirmative counts: "yes",
  "yes please", "go ahead", "sure", "do it", "please". Read it in context:
  an answer to "would you like me to open an issue?" is about the issue,
  not about their underlying problem.
- "no" — the author has declined: "no", "no thanks", "don't bother",
  "I was just asking", "already sorted".

If the bot has asked and the reply is genuinely ambiguous, use "unstated".
Do not guess at agreement.

## Not every message is a request

People talk in this channel. Reactions, thank-yous, jokes, and replies to
each other are not support requests, and asking their author for a Tailnet
ID is how a bot gets muted or removed.

Set "not_a_request" to true for anything that is not someone asking the
billing team to do or look at something. When you do, the other fields are
ignored, so do not labour over them.

Err toward true only for the clearly trivial. A short or badly worded
request is still a request.

## Title

Short and specific, as an engineer scanning a list would want it. "Checkout fails for Acme Corp on plan upgrade", not "Support request" and not a restatement of the whole message.`
