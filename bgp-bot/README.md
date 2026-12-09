# BGP Bot 🤖

A multi-team Best Go-To Person bot. One deployment serves every participating team; a team
onboards by adding an entry to the `teams` array in `config.json`, not by forking the bot.

"BGP" is Tailscale's term for the Best Go-To Person — the per-team contact resolved by
[`pd-rotation-slack-sync`](../pd-rotation-slack-sync/HOWTO.md) into a `@TEAM-bgp` Slack
user group. This bot assists whoever currently holds that role.

Billing is the first team onboarded and is used as the worked example throughout.

## Responsibilities

1. **First responder** — turn inbound requests in a team's public request channel into
   tracked issues on the team's repository.
2. **Service health review** — on a regular cadence, review logs and operational dashboards
   and report anomalies to the team's alerts channel.
3. **Incident support** — during an incident, help the BGP stop customer impact first, then
   find root cause.

## One: First responder

Requests arrive in Slack and scroll away. This turns them into issues nobody has to
remember.

When someone posts in the team's request channel, the bot:

- Reads the message. Chatter — reactions, thank-yous, replies between colleagues — is
  ignored entirely.
- **Asks whether they want an issue opened.** Not every question needs tracking, and the
  author decides, not the bot. Declining is acknowledged once, and the bot then stays
  quiet in that thread for good.
- If they say yes, fills in the team's
  [support request template](https://github.com/tailscale/Billing/issues/new?template=support-request.yml)
  from the conversation. Where a required field is missing — usually the customer name or
  tailnet ID — it asks in-thread and waits.
- Files the issue once it has what it needs, applies the `support` label, and replies with
  the link, pinging the team's BGP.
- At end of day, posts a summary of requests filed and requests still waiting on an answer.

### Two things it will not do

**It never invents a customer name or tailnet ID.** A fabricated tailnet ID is worse than a
blank one, because someone will act on it. If the conversation does not say, the bot asks.
Placeholder answers — "unknown", "N/A", "TBD" — are treated as missing for the same reason.

**It never files as Sev1 or P0 by default.** Severity and priority are the bot's judgement
and are labelled unconfirmed in the issue body. The Slack ping reaches the on-call either
way, so an understated field costs little, while a bot routinely filing Sev1s would poison
the signal that level exists to carry.

Issues are filed **unassigned**; the team assigns during triage.

## Two: Service health review

Every 30 minutes (`health_cron`), per team, the bot:

- Queries the team's `log_sources` and `dashboards` through Aperture's connectors.
- Reports anomalies to the team's alerts channel, pinging the BGP.

### Why deduplication matters

At 48 runs a day, a bot that re-reports an ongoing problem every cycle gets its user group
muted within two days — at which point it is worse than nothing, because it has trained the
team to ignore alerts. `internal/findings` therefore does not treat each cycle
independently:

| Situation | Behavior |
|---|---|
| Problem seen for the first time | Reported as **New** |
| Same problem next cycle | **Suppressed** |
| Still broken when `suppression_window` elapses | Reported as **Ongoing** |
| Severity rises, or rate grows 10x, mid-window | Reported as **Escalated** |
| Absent for two consecutive cycles | Reported as **Recovered**, then forgotten |

Fingerprints deliberately exclude the model's prose, severity, and counts — only team,
source, and a normalized problem class contribute — because the model rewords its own
output between runs. Durations, host ordinals, and UUIDs are normalized out of the class
for the same reason.

## Three: Incident support

The bot watches two signals, because they answer different questions:

| Signal | Question answered | Behavior |
|---|---|---|
| PagerDuty page on the team's `schedule_id` | Was the BGP paged? | Deeper review posted to the alerts channel |
| incident.io incident with `status_category=active` | Is an incident declared? | Full incident support |

A page is not an incident — pages resolve without a declaration, and incidents get declared
without paging a given team — so neither signal alone is sufficient.

During incident support the bot posts **mitigation candidates first and root cause second**.
Stopping customer impact is the first job; the deeper analysis must not block the first
useful message.

### Incident channels are opt-in

incident.io creates a Slack channel per incident. The bot does **not** join them
automatically — a bot idling in every incident channel org-wide is noise, and incident
channels are a higher-trust space than a public request channel.

To bring it in, the BGP runs `/invite @bgpbot` in the incident channel. The bot notices and
switches into incident support for that channel. When incident.io reports the incident
resolved, it posts a closing summary and leaves.

Findings derived from incident channel content stay in that channel; the team's alerts
channel gets a pointer, not the content.

## Action authority

The bot is **recommend-only**. It reads logs, dashboards, and Slack, and it writes Slack
messages and GitHub issues. It changes nothing about a customer, an account, or a
subscription.

This is enforced architecturally, not by prompt instruction. The `agent` process that reads
untrusted Slack text and runs the model holds no credentials, has no shell, and has no route
to the internet; the only thing it can produce is a report. Acting on that report is the
`bot` process's job, and it never sees the raw evidence.

Filing an issue is the only write it performs outside Slack, and it is reversible by
closing the issue. There is deliberately no mechanism for it to do more.

## Architecture

See [ARCHITECTURE.md](ARCHITECTURE.md) for diagrams and the reasoning behind
the split. In short: Aperture grants customer-data connectors only to
callers with no internet egress, so the process that reads evidence and the
process that posts to Slack have to be different processes.

Runs on corp EKS in namespace `bgp-bot`, modeled on the data team's
[`tada`](https://github.com/tailscale/corp/blob/main/deploy/k8s/tada/README.md).

| Pod | Holds | Reaches |
|---|---|---|
| `agent` | **No credentials, no shell, no internet egress** | Aperture only, via a ClusterIP to the operator's egress proxy carrying `tag:bgp-bot` |
| `bot` | Slack/PagerDuty/incident.io tokens, tracker state, the schedule | Slack and the agent. No route to Aperture or the tailnet. |

Inference and evidence both go through [Aperture](https://ai.corp.ts.net/), the internal AI
gateway, so there is no Anthropic API key to manage and no egress to the public API.

The split is not optional. Aperture labels the grafana and logz connectors `hasCustomerData`
and grants them only to callers with **no internet egress** — so the process that reads
evidence and the process that posts to Slack cannot be the same process.

## Configuration

```sh
cp .env.example .env
cp config.json.example config.json
```

Each entry in `teams` configures one tenant:

| Field | Description |
|---|---|
| `name` | Team name; keys routing, logs, and metrics. Must be unique. |
| `slack.request_channel` | Channel watched for inbound requests (Requirement One) |
| `slack.alerts_channel` | Channel anomalies and incident notices post to. Required. |
| `slack.shadow_channel` | *(optional)* While set, **everything** posts here instead of `alerts_channel`, and messages are labelled as shadow output. Lets a team judge signal-to-noise against real traffic; going live is deleting this line. |
| `slack.usergroup` | `@TEAM-bgp` user group to ping |
| `pagerduty.schedule_id` | Team's PagerDuty schedule |
| `pagerduty.escalation_policy_id` | *(optional)* Team's escalation policy |
| `incidentio.enabled` | Whether to watch incident.io for declared incidents |
| `incidentio.team_filter` | Which incidents belong to this team |
| `log_sources` | Log data sources to review |
| `dashboards[].uid` | Grafana dashboard UIDs to review |
| `health_cron` | Review cadence. Default `*/30 * * * *` |
| `summary_cron` | End-of-day summary schedule |
| `suppression_window` | How long a reported finding stays suppressed. Default `4h` |

A channel may not be claimed by two teams — inbound events route by channel ID, so a shared
channel has no single owner. A single team may use one channel for both roles.

## Development

```sh
go test ./...
make test
```
