package sync

import (
	"fmt"
	"strings"

	"github.com/github-deployed-issue-sync/internal/github"
)

// Deployment environments that can be commented on.
const (
	envControl  = "control"
	envConsoled = "consoled"
)

// deployment describes a deployment that an issue's work has landed in.
type deployment struct {
	Env       string // envControl or envConsoled
	SHA       string // the deployed corp commit
	DeployURL string // link to the deployment: prodver page or Buildkite build
	Label     string // human description, e.g. "build #1234"
}

// markerPrefix is the stable part of the hidden marker embedded in every
// comment this tool posts.
//
// Idempotency matches on the prefix, NOT on the full marker. The SHA changes
// with every deployment, so a full-marker match would never hit and each
// deployed issue would be commented on again every single run. Matching the
// prefix gives the invariant "at most one comment per (issue, environment)",
// while the SHA stays in the emitted marker for auditing.
func markerPrefix(env string) string {
	return "<!-- deployed-issue-sync:" + env + ":"
}

// marker is the full hidden marker written into a comment body.
func marker(env, sha string) string {
	return markerPrefix(env) + sha + " -->"
}

// hasMarker reports whether any comment already announces a deployment to env.
func hasMarker(comments []github.IssueComment, env string) bool {
	prefix := markerPrefix(env)
	for _, c := range comments {
		if strings.Contains(c.Body, prefix) {
			return true
		}
	}
	return false
}

// commentBody renders the comment announcing a deployment. org/repo identify
// the repository the deployed commit belongs to, for the commit link.
func commentBody(dep deployment, org, repo string) string {
	commitLink := fmt.Sprintf("[`%s`](https://github.com/%s/%s/commit/%s)", shortSHA(dep.SHA), org, repo, dep.SHA)

	var headline string
	if dep.Label != "" && dep.DeployURL != "" {
		headline = fmt.Sprintf("Deployed to **%s** — [%s](%s) (%s)", dep.Env, dep.Label, dep.DeployURL, commitLink)
	} else if dep.DeployURL != "" {
		headline = fmt.Sprintf("Deployed to **%s** — %s ([deployment](%s))", dep.Env, commitLink, dep.DeployURL)
	} else {
		headline = fmt.Sprintf("Deployed to **%s** — %s", dep.Env, commitLink)
	}

	return fmt.Sprintf("%s\n\nAll linked `%s/%s` pull requests for this issue are included in this deployment.\n\n%s\n",
		headline, org, repo, marker(dep.Env, dep.SHA))
}

// shortSHA abbreviates a commit for display. prodver already returns short
// SHAs; Buildkite returns full ones.
func shortSHA(sha string) string {
	if len(sha) > 9 {
		return sha[:9]
	}
	return sha
}
