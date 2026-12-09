# Creating the GitHub App

bgp-bot files support requests as issues on a team's repository. It
authenticates as a GitHub App rather than a personal access token, so the
credential belongs to the service rather than to a person who may change
teams or leave.

Same approach as `github-deployed-issue-sync`, which already does this.

## TEMPORARY: a personally-owned App is in use

Creating an org-owned App needs org owner or GitHub App manager
permission, which the billing team did not have. An IT request is open to
have one created under `tailscale`. In the meantime a **personally-owned**
App is being used to unblock development.

This must be swapped before the bot carries real traffic. A personally
owned App is tied to one person's account: if they change teams or leave,
the credential goes with them and nobody else can rotate its key. That is
not an acceptable dependency for a service the on-call relies on.

The swap is three environment variables — `GITHUB_APP_ID`,
`GITHUB_APP_INSTALLATION_ID`, and a new private key — plus
`./bgp-bot -github-check` to confirm. No code changes: the auth flow does
not care who owns the App. GitHub also supports transferring App ownership
to an organization, if that turns out to be easier than recreating it.

**Delete this section once the org-owned App is in use.**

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
