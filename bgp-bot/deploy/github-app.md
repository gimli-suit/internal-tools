# Creating the GitHub App

bgp-bot files support requests as issues on a team's repository. It
authenticates as a GitHub App rather than a personal access token, so the
credential belongs to the service rather than to a person who may change
teams or leave.

Same approach as `github-deployed-issue-sync`, which already does this.

## Create it

Organization settings → Developer settings → GitHub Apps → **New GitHub App**.
(`https://github.com/organizations/tailscale/settings/apps/new`)

| Field | Value |
|---|---|
| **GitHub App name** | `bgp-bot` |
| **Homepage URL** | the repo URL, or anything — unused |
| **Webhook** | **Uncheck "Active"**. The bot polls and uses Slack for ingress; it needs no inbound webhook, and leaving it on means an endpoint to run and secure for nothing. |

**Repository permissions** — exactly one:

| Permission | Access |
|---|---|
| **Issues** | **Read and write** |

Nothing else. Not Contents, not Pull requests, not Administration. The bot
files issues and assigns them; any further access is capability it will
never use. `Metadata: Read-only` is added automatically by GitHub and
cannot be removed.

**Where can this App be installed?** Only on this account.

## Install it

After creating: **Install App** → choose the organization → **Only select
repositories** → pick `Billing`.

Scoping to one repository matters. An App installed org-wide with
`Issues: write` can file and edit issues in every repository Tailscale
owns; scoped, its blast radius is the one repo it works in.

## Collect three values

1. **App ID** — on the App's General page, near the top.
2. **Installation ID** — after installing, the browser URL ends in it:
   `.../settings/installations/78901234` → `78901234`.
3. **Private key** — General page → Private keys → **Generate a private
   key**. Downloads a `.pem`. GitHub does not keep a copy; losing it means
   generating a new one.

## Wire it up locally

The `.pem` is a credential. Put it outside the repo, or rely on the
`*.pem` entry already in the top-level `.gitignore`.

```sh
# in bgp-bot/.env
GITHUB_APP_ID=123456
GITHUB_APP_INSTALLATION_ID=78901234
GITHUB_APP_PRIVATE_KEY_PATH=/absolute/path/to/bgp-bot.private-key.pem
GITHUB_OWNER=tailscale
GITHUB_REPO=Billing
```

## Verify

```sh
make build && ./bgp-bot -github-check
```

Expected:

```
ok    authenticated as App 123456, installation 78901234
ok    issues: write
      also granted: metadata: read
```

If the App lacks `Issues: write` the check says so by name, rather than
letting it surface as a 403 the first time someone files a real request.

Then, optionally, file a real issue end to end:

```sh
./bgp-bot -github-check -file-test-issue
```

This creates one clearly-marked test issue on the repo and prints the URL.
Check that it renders like a human-submitted support request — the
`### Severity level` headings, the `support` label — then close it.

## For deployment

Store in Setec under `prod/buildkite/k8s/bgp-bot/`:

- `github-app-id`
- `github-app-installation-id`
- `github-app-private-key`

The private key is mounted as a file, so the deploy must write it to the
path `GITHUB_APP_PRIVATE_KEY_PATH` points at.
