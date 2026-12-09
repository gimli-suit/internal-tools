# bgp-bot architecture

How the system is put together, and — more usefully — why it is split the
way it is. Almost every structural decision here traces back to one
constraint, so that constraint comes first.

## The constraint that shapes everything

Aperture, Tailscale's internal AI gateway, labels its connectors by whether
they expose customer data. Access is granted by device posture, and the rule
is enforced by a test in `corp/deploy/acls/acls_test.go`:

| Caller posture | Connectors it may use |
|---|---|
| `posture:llm` — LLM sandbox **with** internet egress | `label:noCustomerData` only |
| `posture:llmNoEgress` — LLM sandbox **without** internet egress | `noCustomerData` **and** `hasCustomerData` |
| `posture:employeeDevice` — managed employee device | `noCustomerData` and `hasCustomerData` |

The logic is simple: a caller that can read customer data and also reach the
internet can exfiltrate it. So reading customer data costs you your internet
access.

Both evidence sources bgp-bot needs are on the restricted side. Grafana is
labelled `hasCustomerData`, and the logz connector is granted only to
no-egress or managed devices, commented *"It contains personal data"*
(`corp.hujson:7619`).

**A single process therefore cannot both read the evidence and post to
Slack.** Posting needs internet egress; reading needs its absence. That is
why bgp-bot is two processes rather than one, and why `tada`, the data
team's bot, is built the same way.

## System shape

```
                     ┌───────────────────────── Slack ──────────────────────────┐
                     │  #billing (requests)        #billing-alerts (findings)   │
                     └─────────────────────────────┬────────────────────────────┘
                                                   │ HTTPS :443
                                                   │
┌──────────────────────── Kubernetes: namespace bgp-bot ─────────────────────────┐
│                                                  │                             │
│   ┌──────────────────────────────┐               │                             │
│   │  bot                         │◀──────────────┘                             │
│   │                              │                                             │
│   │  • the schedule (30 min)     │   HAS: Slack/PagerDuty/incident.io tokens,  │
│   │  • tracker state (PVC)       │        internet egress, tracker state       │
│   │  • decides what to say       │   HAS NOT: any route to Aperture or tailnet │
│   │  • posts to Slack            │                                             │
│   └──────────────┬───────────────┘                                             │
│                  │ POST /review  (bearer token)                                │
│                  │ ◀── Observation: findings + unavailable sources             │
│   ┌──────────────▼───────────────┐                                             │
│   │  agent                       │   HAS: nothing. No credentials, no shell,   │
│   │                              │        NO internet egress                   │
│   │  • runs the model            │   HAS NOT: any way to act on the world      │
│   │  • gathers evidence          │                                             │
│   │  • reports what is broken    │                                             │
│   └──────────────┬───────────────┘                                             │
│                  │ HTTP to a ClusterIP                                         │
│   ┌──────────────▼───────────────┐                                             │
│   │  Service: aperture           │  ExternalName, annotated                    │
│   │  (Tailscale operator proxy)  │  tailscale.com/tags: tag:bgp-bot            │
│   └──────────────┬───────────────┘                                             │
└──────────────────┼─────────────────────────────────────────────────────────────┘
                   │ WireGuard, as tag:bgp-bot
     ┌─────────────▼──────────────────── corp tailnet ───────────────────────────┐
     │   Aperture  (ai.corp.ts.net)                                              │
     │     ├── inference: claude-opus-5                                          │
     │     └── connectors ──▶ grafana-mcp ──▶ grafana-vm   [hasCustomerData]     │
     │                   └──▶ logzui-mcp  ──▶ logz0        [hasCustomerData]     │
     └───────────────────────────────────────────────────────────────────────────┘
```

Note what is **not** in the diagram: any arrow from `agent` to the internet,
and any arrow from `bot` to the tailnet. Those absences are the design.

## Why the agent is not a tailnet node

The obvious way to give the agent a tailnet identity is to embed `tsnet`, as
`logzui-mcp` does. That was the original plan here and it is wrong, for a
reason worth recording so nobody re-proposes it.

`tsnet` needs UDP to STUN and DERP, plus TCP 443 to the control plane and
relays. Expressed as a NetworkPolicy that is a hole to `0.0.0.0/0` on
443 — arbitrary internet egress wearing a hat. The pod could tunnel anything
out of it, so the no-egress posture the connectors depend on would be a
claim we could not back.

Routing through the Tailscale operator's egress Service instead:

- the agent pod talks to a **ClusterIP** and needs no internet access at all;
- the operator's proxy pod does the tailnet work, carrying `tag:bgp-bot` via
  the `tailscale.com/tags` annotation;
- the agent's NetworkPolicy can then name the proxy pods specifically and
  permit nothing else.

So the agent gets a tailnet identity for Aperture to attribute *and* a
no-egress guarantee that is true. This is what `tada` does, for the same
reason.

## One review cycle

```
bot                        agent                    Aperture            Slack
 │                           │                          │                 │
 ├─ load state ──────────────┤                          │                 │
 │   (per-team JSON on PVC)  │                          │                 │
 │                           │                          │                 │
 ├─ POST /review ───────────▶│                          │                 │
 │                           ├─ tools/list ────────────▶│                 │
 │                           │◀─ available tools ───────┤                 │
 │                           │                          │                 │
 │                           ├─ gather: prompt + tools ▶│                 │
 │                           │◀─ "call query_logs" ─────┤                 │
 │                           ├─ tool call ─────────────▶│                 │
 │                           │◀─ log entries ───────────┤   (loops, max 8)│
 │                           │                          │                 │
 │                           ├─ report: schema, no tools▶                 │
 │                           │◀─ findings JSON ─────────┤                 │
 │◀─ Observation ────────────┤                          │                 │
 │                           │                          │                 │
 ├─ tracker.Observe()        │   suppress / escalate / recover            │
 ├─ notify.Messages()        │   only what survives                       │
 ├─ post ────────────────────┼──────────────────────────┼────────────────▶│
 ├─ save state               │                          │                 │
 ▼                           ▼                          ▼                 ▼
```

Two orderings in that sequence are load-bearing:

**The tracker advances only after a successful review.** A failed cycle is
never recorded as "nothing observed" — otherwise two consecutive outages
would trip the two-quiet-cycles rule and post an all-clear for a problem
that never went away.

**State is saved only after every message posts.** The alternative marks a
finding as reported when nobody saw it, so it stays suppressed and the
on-call never learns about a live problem. A duplicate next cycle is an
annoyance; silence is a missed incident.

## Why the gather and report phases are separate requests

The agent talks to the model twice per review: once with tools and no output
schema, once with a schema and no tools.

They are separate because it could not be verified offline that tool use and
`output_config.format` coexist on one request, and guessing would have
produced a runtime surprise. Keeping them apart also means only the report
response is schema-validated, which is the point of having a schema — a
gather reply that happens to parse as JSON is not the same as one the API
guaranteed.

## Request intake (Requirement One)

Intake runs as a **single process**, unlike the health review. It needs
inference, Slack and GitHub — none of which are Aperture's customer-data
connectors — so the no-egress split does not apply to it.

```
someone posts in the request channel
        │
        ├─ chatter (reaction, thanks, aside)? ──▶ silence
        │
        ▼
   "Would you like me to open an issue?"
        │
        ├─ "no"  ──▶ acknowledge once, then stay quiet in that thread for good
        │
        └─ "yes"
             │
             ├─ required fields missing? ──▶ ask in-thread, wait
             │                                    │
             │        ◀───────── reply ───────────┘
             ▼
        file the issue, apply the support label, reply with the link
```

Four properties are load-bearing:

**The author decides whether an issue exists.** Not every question needs
tracking, and a bot that files one for each is a bot whose output nobody
trusts.

**The bot never invents a customer name or tailnet ID.** A fabricated
tailnet ID is worse than a blank one, because someone will act on it.
Placeholder answers — "unknown", "N/A", "TBD" — count as missing for the
same reason.

**The bot's own questions are part of the transcript** sent to the model.
"yes" means nothing without the question it answers.

**It never asks the same question twice in a row.** Whatever the reason a
reply cannot be understood, the thread goes quiet and stays pending for
the end-of-day summary, rather than looping in the channel. This is a
backstop for a real failure: a field the handler branched on was missing
from the model's schema, so it could never be answered.

Note that GitHub issue *forms* cannot be submitted through the API — the
REST endpoint takes plain markdown. The bot renders a body in the exact
shape GitHub produces for a submitted form, and applies the template's
label explicitly, because the web form does both and the API does
neither.

## Noise control

A bot that posts every 30 minutes gets muted. `internal/findings` exists to
prevent that, and it is the most carefully tested package here.

```
model reports a finding
        │
        ├─ fingerprint = sha256(team, source, normalize(class))
        │     normalize strips case, whitespace, UUIDs, and all digits,
        │     so "timeout after 30s" and "after 45s" are one problem
        │
        ▼
   seen before?
        │
   no ──┴──▶ New ─────────────────────────────▶ post, ping the group
        │
   yes ─┬──▶ severity rose, or rate ×10? ─ yes ▶ Escalated ▶ post, say why
        │
        ├──▶ within the suppression window? ── yes ▶ (silence)
        │
        └──▶ window elapsed ─────────────────────▶ Ongoing ▶ post as "still broken"

absent for 2 consecutive cycles ────────────────▶ Recovered ▶ post, ping nobody
                                                              then forget it
```

The fingerprint deliberately excludes the model's prose, severity, and
counts. The model rewords its own output between runs; if that changed the
fingerprint, nothing would ever be suppressed. Keeping `class` stable is a
contract between the prompt and the tracker, and both sides are tested.

Recovery pings nobody. Interrupting the on-call to say nothing is wrong is
how a bot earns a mute.

## Failure behaviour

| What fails | What happens | Why |
|---|---|---|
| One MCP server unreachable | Review proceeds; the gap is named in the report | Reviewing logs alone beats skipping the cycle, but a quiet result must not be mistaken for a clean one |
| All MCP servers unreachable | Cycle fails, nothing posted | With no evidence the model would report no problems, which reads exactly like health |
| Model refuses (HTTP 200, no content) | Cycle fails loudly | Decoding it would yield an empty result and a false all-clear |
| Aperture unreachable | Cycle fails, state untouched | Next cycle retries; two failures must not look like recovery |
| Slack posting fails | Cycle fails, state untouched | Findings are retried rather than silently suppressed |
| State file corrupt | Logged, cycle proceeds from empty | A bad file must not wedge the bot permanently |
| MCP session expires mid-review | Client re-initialises and retries once | Sessions last 90s; an agent loop routinely idles longer |

## Packages

| Package | Runs in | Responsibility |
|---|---|---|
| `findings` | bot | fingerprinting, suppression, escalation, recovery, atomic state persistence |
| `cycle` | bot | one team's cycle: restore, review, post, persist |
| `notify` | bot | findings → Slack messages |
| `slack` | bot | posting, threading, bounded rate-limit retry |
| `intake` | intake | the request conversation: ask, remember, file |
| `github` | intake | issue creation in GitHub issue-form shape |
| `ghauth` | intake | GitHub App tokens, cached, permission-checked at startup |
| `socketmode` | intake | Slack event ingress over an outbound WebSocket |
| `pagerduty` | intake | who currently holds the pager, read-only |
| `review` | agent | one review: discover tools, prompt, parse |
| `aperture` | agent | gateway client and the bounded two-phase agent loop |
| `tools` | agent | namespaced tool surface over one or more MCP servers |
| `mcp` | agent | MCP client with transparent session recovery |
| `agentapi` | both | the HTTP seam; `Client` satisfies `cycle.Reviewer` |
| `config` | both | teams array, validation, shadow channels |

`cycle.Reviewer` is an interface, which is what lets the same code run as
one process in tests and two in production.

## Shadow mode

Every team starts with `shadow_channel` set. While it is, **all** output goes
to that channel and no user group is pinged — enforced in `notify`, not left
to operator discipline.

Going live is deleting one line of config. Nothing else changes, and until
it is deleted the bot is structurally incapable of reaching a real alerts
channel.

## What is deliberately absent

- **No execute.** The bot recommends; humans act. Filing an issue is the
  only write it performs outside Slack, and closing the issue reverses it.
  There is deliberately no mechanism for it to change a customer, an
  account, or a subscription.
- **No `channels:join` or `chat:write.public`.** Incident-channel
  participation is by `/invite`, so the bot cannot put itself anywhere.
- **No Anthropic API key.** Aperture authenticates by tailnet identity.
- **No cron parser, no SQLite, no second runtime.** Each was considered and
  rejected as a dependency the problem does not justify.

## Open

MCP access is unresolved. The connectors are reachable only through
Aperture, and Aperture currently exposes only its own tools to API callers.
Whether a tagged service can hold a posture that qualifies for
`hasCustomerData` connectors is the open question; the no-egress split above
is what makes the answer possible to say yes to.
