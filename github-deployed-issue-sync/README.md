# github-deployed-issue-sync

Automatically updates GitHub Project V2 issues when their linked PRs have been deployed to production. The tool does three things:

1. **Marks issues as shipped** — Sets the status to "Shipped" when all linked PRs are deployed to control
2. **Assigns iterations** — Sets the iteration field based on when the issue was closed
3. **Comments on deployments** — Posts a comment on the issue when its work reaches control or consoled (optional, off by default)

consoled and control are deployed separately, so they are tracked from different sources: control from prodver, consoled from the Buildkite `deploy-consoled` pipeline. Only control drives the Shipped status; consoled is comment-only.

## Project board requirements

The GitHub Project V2 board must be set up with the following fields and values for the app to work correctly.

### Status field

The project must have a **Status** field (single select) with at least the following options:

| Option | Purpose |
|--------|---------|
| **Done** | Issues considered complete. The app checks these for iteration assignment. |
| **Shipped** | Issues whose linked PRs have been deployed. The app sets this status automatically. |

The "Shipped" option name is matched with normalized whitespace, so "🚢 Shipped" or "🚢  Shipped" both work. Other status values (Triage, Backlog, In Progress, etc.) are ignored by the app — you can name them however you like.

### Iteration field

The project must have an **Iteration** field named exactly **"Iteration"**. The app reads the configured iterations (both active and completed) and matches issues to them by close date.

- Iterations should ideally cover contiguous date ranges with no gaps
- If an issue is closed during a gap between iterations, the app assigns it to the most recently ended iteration
- Issues closed before the earliest iteration will not be assigned an iteration

### Issues

For the app to process an issue, it must meet these criteria:

- **Added to the project board** — only issues on the board are visible to the app
- **Closed** — open issues are skipped entirely
- **Has linked PRs** — PRs must be linked via the Development sidebar (ConnectedEvent) or by referencing the issue in a PR description/comment (CrossReferencedEvent). At least one linked PR must be merged and in the target repo.
- **In the target repo or a repo the app is installed on** — issues from repos the app cannot access will appear as `null` and be skipped

### What the app will NOT do

- Overwrite an existing iteration value — if an issue already has an iteration set, the app leaves it alone
- Mark open issues as shipped — issues must be closed first
- Process issues from repos the app isn't installed on — the GitHub App must have access to the repo where the issue lives
- Close issues — the app only updates the Status and Iteration project fields, and optionally adds comments
- Change the Shipped status based on consoled — consoled deployments are announced in comments only

## How it works

### Shipping status

1. Fetches the deployed `tailscale/corp` commit SHA from prodver (supports both HTML and JSON endpoints)
2. Queries all items in the configured GitHub Project V2 via GraphQL
3. For each closed issue that isn't already shipped:
   - Finds linked PRs via timeline events (both `ConnectedEvent` and `CrossReferencedEvent`)
   - For merged PRs in the target repo, uses the GitHub compare API to check if the merge commit is included in the deployed SHA (works with squash merges)
   - If all corp PRs are deployed, updates the project status to "Shipped"

### Iteration assignment

After the shipping pass, the tool runs a second pass over all issues with status "Done" or "Shipped" that don't have an iteration set:

1. Reads the issue's `closedAt` date
2. Finds the iteration whose date range contains that date
3. If the close date falls in a gap between iterations, assigns the most recently ended iteration
4. Sets the iteration field on the project item

### Deployment comments

Optional and disabled by default. When enabled, a third pass runs after the shipping and iteration passes and posts a comment on issues whose work has reached a deployment:

- **control** — posted only for issues that transition to Shipped during that run. Items already at Shipped are never commented on, so turning this on does not touch historical issues.
- **consoled** — posted for any board issue whose merged corp PRs are all included in the current `deploy-consoled` build. This pass deliberately does *not* skip Shipped items: work normally reaches control before consoled, so filtering on status would suppress almost every consoled comment.

Each comment ends with a hidden marker, e.g.:

```html
<!-- deployed-issue-sync:consoled:abc1234 -->
```

Before posting, the tool reads the issue's existing comments and skips if a marker for that environment is already present. The match is on the `<!-- deployed-issue-sync:<env>:` **prefix**, not the full marker — the SHA changes with every deployment, so matching the whole marker would re-comment on every issue on every run. The effective guarantee is **at most one comment per issue per environment, ever**.

Four guards bound the blast radius, because a comment notifies every subscriber and cannot be recalled:

| Guard | Effect |
|-------|--------|
| `comments.enabled` | Off by default; nothing is posted until explicitly enabled |
| `comments.min_closed_at` | Required. Issues closed before this date are never commented on — this is what stops the first run from commenting on every historical issue |
| `comments.max_per_run` | Caps comments per run (default 10). Remaining candidates are picked up on later runs |
| `-dry-run` | Logs `would comment` lines without any write |

If existing comments cannot be read, the tool skips posting rather than risk a duplicate.

### PR detection

The tool detects linked PRs through two GitHub timeline event types:

- **ConnectedEvent** — PRs manually linked via the "Development" sidebar
- **CrossReferencedEvent** — PRs that reference the issue (merged PRs only, regardless of `willCloseTarget`)

Cherry-picked commits are not detected: the compare API reports them as `diverged` rather than `behind`, so an issue whose work was cherry-picked onto a release branch will not be marked shipped or commented on.

### Caching and performance

- Ancestor check results are cached per repository, deployed SHA, and commit, so multiple issues linking the same PR only make one API call. The deployed SHA is part of the key because a commit can be in the control deployment but not in consoled.
- Existing issue comments are read lazily, only for issues that are actually deployment candidates
- The tool paginates through all project items (100 per page)
- Default timeout is 15 minutes to handle large projects

## Setup

### 1. Create a GitHub App

1. Go to your organization's Settings > Developer settings > GitHub Apps > New GitHub App
2. Fill in a name and homepage URL (can be any valid URL)
3. Uncheck **Active** under Webhook (this tool doesn't use webhooks)
4. Set the following permissions:
   - **Repository permissions:**
     - Contents: Read-only
     - Issues: Read and write (read-only is enough if deployment comments stay disabled)
     - Pull requests: Read-only
   - **Organization permissions:** Projects: Read and write
5. Under "Where can this GitHub App be installed?", select **Only on this account**
6. Click **Create GitHub App**
7. Note the **App ID** from the app's General page
8. Under **Private keys**, click **Generate a private key** — this downloads a `.pem` file

**Important:** When you update the app's permissions after initial creation, an org admin must approve the new permissions at Settings > GitHub Apps > your app before they take effect.

### 2. Install the GitHub App

1. From your app's settings page, click **Install App** in the left sidebar
2. Click **Install** next to your organization
3. Choose **Only select repositories** and pick the target repository (e.g., `corp`)
4. Click **Install**
5. Note the **Installation ID** from the URL after installation:
   ```
   https://github.com/organizations/tailscale/settings/installations/78901234
   ```

### 3. Configure

Copy the example files and fill in your values:

```sh
cp .env.example .env
cp config.json.example config.json
```

**.env** — GitHub App credentials:

```
GITHUB_APP_ID=123456
GITHUB_APP_INSTALLATION_ID=78901234
GITHUB_APP_PRIVATE_KEY_PATH=/path/to/your-app.private-key.pem
```

| Variable | Description |
|----------|-------------|
| `GITHUB_APP_ID` | App ID from the GitHub App settings page |
| `GITHUB_APP_INSTALLATION_ID` | Installation ID from the URL after installing on your org |
| `GITHUB_APP_PRIVATE_KEY_PATH` | Path to the `.pem` private key file |
| `GITHUB_APP_PRIVATE_KEY` | Alternative: raw PEM content with literal `\n` for newlines. Takes precedence over `_PATH`. |
| `BUILDKITE_API_TOKEN` | Required only when config.json has a `buildkite` section. Create at [buildkite.com/user/api-access-tokens](https://buildkite.com/user/api-access-tokens), scoped to the `tailscale` organization, with `read_builds` (required) and `read_pipelines` (used by `-check-buildkite`). |

**config.json** — sync targets:

```json
{
  "prodver_url": "http://prodver/control",
  "shard_name": "control",
  "github_org": "tailscale",
  "github_repo": "corp",
  "projects": [
    {"project_number": 150, "name": "Product Growth"},
    {"project_number": 200, "name": "Platform"}
  ]
}
```

| Field | Description |
|-------|-------------|
| `prodver_url` | Prodver endpoint URL. Supports both HTML (multi-server table) and JSON (single-server) responses. |
| `shard_name` | Shard name to read the deployed SHA from (e.g., `control`, `shard1`) |
| `github_org` | GitHub organization that owns the project |
| `github_repo` | Repository to check merge commits against |
| `projects` | Array of projects to sync. Each entry has `project_number` (required) and `name` (optional, for logging). |
| `buildkite` | Optional. Consoled deployment source. Omit it entirely to disable consoled detection. |
| `comments` | Optional. Deployment comments. Omit it entirely (or set `enabled: false`) to post nothing. |

For backward compatibility, a single `"project_number": 150` field is also accepted instead of the `projects` array.

Each project board is validated before syncing. Projects missing a "Shipped" status option are skipped with a warning. Projects without an "Iteration" field will still have shipping status updated but iteration assignment will be skipped.

#### buildkite

```json
"buildkite": {
  "org": "tailscale",
  "pipeline": "deploy-consoled",
  "branch": "main",
  "require_job": "Deploy consoled",
  "sha_source": "commit"
}
```

| Field | Description |
|-------|-------------|
| `org` | Required. Buildkite organization slug. |
| `pipeline` | Required. Pipeline slug — `deploy-consoled` for `https://buildkite.com/tailscale/deploy-consoled/builds`. |
| `state` | Optional build filter, e.g. `passed`. See the warning below — this is not sufficient on its own for `deploy-consoled`. |
| `branch` | Optional build filter, e.g. `main`. |
| `meta_data` | Optional build meta-data filters, sent as `meta_data[key]=value`. Unused on `deploy-consoled`, which carries no custom meta-data. |
| `require_job` | A job that must have **passed** for the build to count as a deployment. Matched exactly against the job's name or label. |
| `scan_limit` | How many recent builds to scan for one whose `require_job` passed (default 30). |
| `sha_source` | Where the deployed corp commit is read from: `commit` (default, the build's own commit), `meta_data:<key>`, or `env:<KEY>`. |

The newest build matching the filters is treated as the current consoled deployment.

**A build's `state` is not proof it deployed.** On `deploy-consoled` the deploy step sits behind a manual block ("Deploy consoled after confirming control…"). If nobody releases that block, the build still reports `state: "passed"` while the `Deploy consoled` job stays `blocked` and consoled is never updated — builds #16 and #19 are real examples. Filtering on `state` alone would announce deployments that never happened, which is why `require_job` exists. Because Buildkite cannot filter on job state, the client scans back up to `scan_limit` builds for the newest one that genuinely deployed.

**Run `make check-buildkite` before setting these.** It prints the pipeline's repository, the raw meta-data/env/jobs of recent builds, and — once `require_job` is set — a `[deployed]` / `[NOT deployed]` marker per build. If the pipeline's repository is not `tailscale/corp`, `sha_source: "commit"` is wrong and the deployed corp SHA must come from meta-data or env instead.

#### comments

```json
"comments": {
  "enabled": true,
  "min_closed_at": "2026-08-01",
  "max_per_run": 10,
  "control": true,
  "consoled": true
}
```

| Field | Description |
|-------|-------------|
| `enabled` | Master switch. Defaults to false. |
| `min_closed_at` | **Required when enabled.** `2006-01-02` or RFC 3339. Issues closed before this are never commented on. Set it to roughly the day you turn comments on. |
| `max_per_run` | Max comments per run. Omit for the default of 10; `-1` for unlimited. |
| `control` | Comment on control deployments. Defaults to true. |
| `consoled` | Comment on consoled deployments. Defaults to true, and requires a `buildkite` section. |

## Usage

### Make targets

| Target | Description |
|--------|-------------|
| `make build` | Build the binary |
| `make run` | Build and run |
| `make dry-run` | Build and run in dry-run mode (logs changes without applying them, saves output to `dry-run.log`) |
| `make check-auth` | Verify GitHub App authentication, permissions, project access, and comment settings |
| `make check-buildkite` | Print recent builds from the deploy pipeline to determine the right filters and `sha_source` |
| `make test` | Run all tests |
| `make clean` | Remove the built binary |
| `make install` | Install binary to `/usr/local/bin`, config to `/etc/github-deployed-issue-sync` |
| `make install-cron` | Install as a cron job running hourly |
| `make verify-cron` | Check that the cron job, binary, and log file are in place |
| `make uninstall-cron` | Remove the cron job |

### Flags

| Flag | Description |
|------|-------------|
| `-dry-run` | Log what would change without making any updates |
| `-check-auth` | Print token permissions, accessible repos, comment settings, and test project/issue access |
| `-check-buildkite` | Print recent builds from the configured deploy pipeline, then exit. Does not require GitHub credentials. |
| `-buildkite-builds N` | Number of builds to print with `-check-buildkite` (default 5) |

### Running as a cron job

```sh
make install-cron
```

This installs the binary, sets up config at `/etc/github-deployed-issue-sync/` (with `0700` permissions), creates a log file at `/var/log/github-deployed-issue-sync/`, and adds a cron entry that runs hourly.

To verify the installation:

```sh
make verify-cron
```

### Enabling deployment comments

Comments are permanent and notify every subscriber, so roll them out in this order:

1. Set the App's **Issues** permission to Read and write, and have an org admin approve it.
2. Run `make check-auth` and confirm the permissions map shows `issues: write`.
3. Run `make check-buildkite` and set `buildkite.state` / `branch` / `meta_data` / `sha_source` from what it prints. Confirm the resolved SHA resolves at the printed `github.com/.../commit/<sha>` URL.
4. Set `comments.enabled: true` with `min_closed_at` near today and `max_per_run: 2`.
5. Run `make dry-run` and count the candidates:

   ```sh
   grep -c "would comment" dry-run.log
   ```

   More than a handful means the cutoff is too far back.
6. Let one hourly run go live, inspect the two real comments, then raise `max_per_run` to 10.

### Troubleshooting

**"Resource not accessible by integration"** — The GitHub App is missing required permissions, or updated permissions haven't been approved by an org admin. Run `make check-auth` to see the actual token permissions.

**Issues returning `null` content** — The app can only read issues from repositories it's installed on. Issues from other repos in the project will show as `null` and be skipped.

**"shard not found in prodver output"** — The `shard_name` in config.json doesn't match any entry on the prodver page. The prodver endpoint may also return JSON (single-server) instead of HTML (multi-server table) — both formats are supported.

**Context deadline exceeded** — The 15-minute timeout was reached. This can happen with very large projects on the first run. Subsequent runs are faster due to caching.

**"403 creating comment" / "check that the GitHub App has Issues: write"** — The App still has Issues set to Read-only, or the permission bump hasn't been approved by an org admin. Run `make check-auth`; the permissions map must show `issues: write`.

**Consoled comments never appear** — In order of likelihood:

1. `sha_source` is wrong, so the resolved SHA isn't a `tailscale/corp` commit. The log will show `consoled deployment SHA not found in target repo`. Run `make check-buildkite` and check the pipeline's repository.
2. `comments.min_closed_at` is more recent than the issues you expect — check `skip_before_cutoff` in the `deployment comment pass complete` log line.
3. `max_per_run` was hit — check `suppressed_by_cap`.
4. The filters match no build — the log will show `no consoled deployment found` with the filters used. If `require_job` is set and no build within `scan_limit` released its manual deploy block, this is correct behavior, not a bug.

**"missing required environment variable: BUILDKITE_API_TOKEN"** — config.json has a `buildkite` section but `.env` doesn't have the token. Either add the token or remove the `buildkite` section (and set `comments.consoled: false`) to disable consoled detection.

**Buildkite is down** — Consoled fetch failures are logged as warnings and skipped; the status and iteration passes still run and the tool still exits 0.
