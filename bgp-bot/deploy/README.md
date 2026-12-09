# Deploying bgp-bot

Manifests and the ACL change for running bgp-bot on corp EKS (`use1_eks`).

## Where these files belong

They live here for now so they review alongside the code. Corp's convention
is that deployed services keep their manifests in `corp/deploy/k8s/<name>/`
with a `deploy.sh` that Buildkite runs — see `corp/deploy/k8s/tada/` and
`corp/deploy/k8s/grafana-mcp/`. **Before the first real deploy these should
move to `corp/deploy/k8s/bgp-bot/`**, following whichever pattern the infra
team prefers: `tada` clones its source at deploy time from a separate repo,
which is the closer precedent given the code lives in `internal-tools`.

## Two deviations from the approved plan

See [`../ARCHITECTURE.md`](../ARCHITECTURE.md) for the full reasoning.

**Two Deployments, not CronJobs.** Aperture grants customer-data connectors
only to callers with no internet egress, and the bot needs internet egress
for Slack. So reading and posting are separate pods, and both are
long-running — Milestone 2 needs that anyway for Slack Socket Mode.

**Operator egress Services, not tsnet.** Embedding tsnet would require UDP
to STUN/DERP and TCP 443 to control, which is arbitrary internet egress by
another name, and would make the no-egress posture claim untrue. The
operator's proxy carries `tag:bgp-bot` instead, and the agent pod reaches it
on a ClusterIP with no internet access at all. Same pattern as
`corp/deploy/k8s/tada/`.

## Order of operations

1. **Merge the ACL change** in `deploy/acl.diff`. Section 3 is conditional —
   read the note before including it.
2. **Provision Setec secrets** under `prod/buildkite/k8s/bgp-bot/`:
   `slack-bot-token`, `slack-app-token`, `pagerduty-api-token`,
   `incidentio-api-token`. There is deliberately no Aperture key: Aperture
   authenticates by tailnet identity.
3. **Create the ECR repo and Buildkite pipeline**, matching `deploy-tada`
   and `deploy-grafana-mcp`.
4. **Generate the shared agent token** so the bot can authenticate to the
   agent, mirroring `tada-tokens`:

   ```sh
   kubectl -n bgp-bot create secret generic bgp-bot-tokens \
     --from-literal=agent-api="$(openssl rand -hex 32)"
   ```

5. **Apply the manifests** — namespace, networkpolicy, egress, the ConfigMap
   holding `config.json`, then bot and agent.
6. **Invite the bot** to each team's channels: `/invite @bgpbot`.

No tailnet node bootstrap is needed: the Tailscale operator provisions the
egress proxy from the annotation on `egress.yaml`.

## Verifying a deploy

```sh
kubectl -n bgp-bot get pods
kubectl -n bgp-bot logs deploy/bot
kubectl -n bgp-bot logs deploy/agent
kubectl -n bgp-bot exec deploy/bot -- ls -la /var/lib/bgp-bot   # per-team state

# The agent must NOT be able to reach the internet. This should fail.
kubectl -n bgp-bot exec deploy/agent -- wget -qO- --timeout=5 https://slack.com || echo "correctly blocked"
```

A healthy first boot logs the tailnet node coming up, then one review cycle
per team per `health_cron` interval.

## Going live

Every team starts with `shadow_channel` set, so all output goes to a scratch
channel and no user group is pinged. Run that way for about a week and read
the output as the on-call would.

Going live is deleting the `shadow_channel` line for that team. Nothing else
changes, and nothing can reach a real alerts channel until it is removed.
