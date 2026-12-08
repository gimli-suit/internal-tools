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

**A Deployment, not CronJobs.** The plan specified CronJobs, matching the
other tools in `internal-tools`. That is wrong once the pod is a tsnet node:
a CronJob would join and leave the tailnet every 30 minutes, churning node
state for no benefit. A long-running Deployment that sleeps between cycles
keeps one stable identity, and Milestone 2 needs a long-running process
regardless for the Slack Socket Mode connection.

**tsnet in the binary, not an operator egress Service.** `tada` uses the
Tailscale operator's egress Services. That does not work here, because
Aperture authenticates and attributes callers by tailnet whois: behind an
operator proxy it would see the proxy, not `tag:bgp-bot`. As a tsnet node it
sees the bot. That matters for rate limiting, for audit, and for any
per-identity connector grant the Aperture team may want to make. The pattern
is `corp/deploy/k8s/logzui-mcp/`, which does exactly this.

## Order of operations

1. **Merge the ACL change** in `deploy/acl.diff`. Section 3 is conditional —
   read the note before including it.
2. **Provision Setec secrets** under `prod/buildkite/k8s/bgp-bot/`:
   `slack-bot-token`, `slack-app-token`, `pagerduty-api-token`,
   `incidentio-api-token`. There is deliberately no Aperture key: Aperture
   authenticates by tailnet identity.
3. **Create the ECR repo and Buildkite pipeline**, matching `deploy-tada`
   and `deploy-grafana-mcp`.
4. **Apply the manifests** — namespace, rbac, pvc, networkpolicy, then the
   ConfigMap holding `config.json`, then the deployment.
5. **Bootstrap the tailnet node**, which needs cluster write access
   (`group:infra`, `group:security`, `group:oncall`, or a tailnet admin):

   ```sh
   ./tool/go run ./cmd/tsnetk8sboot ./deploy/k8s/bgp-bot < authkey.txt
   ```

6. **Invite the bot** to each team's channels: `/invite @bgpbot`.

## Verifying a deploy

```sh
kubectl -n bgp-bot get pods
kubectl -n bgp-bot logs deploy/bgp-bot
kubectl -n bgp-bot exec deploy/bgp-bot -- ls -la /var/lib/bgp-bot   # per-team state
```

A healthy first boot logs the tailnet node coming up, then one review cycle
per team per `health_cron` interval.

## Going live

Every team starts with `shadow_channel` set, so all output goes to a scratch
channel and no user group is pinged. Run that way for about a week and read
the output as the on-call would.

Going live is deleting the `shadow_channel` line for that team. Nothing else
changes, and nothing can reach a real alerts channel until it is removed.
