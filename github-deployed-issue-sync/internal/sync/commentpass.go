package sync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/github-deployed-issue-sync/internal/buildkite"
	"github.com/github-deployed-issue-sync/internal/github"
)

// commentCounters tracks why comments were or weren't posted, logged in the
// same style as the shipping and iteration passes.
type commentCounters struct {
	posted        int
	notCandidate  int
	beforeCutoff  int
	alreadyInRun  int
	suppressedCap int
	alreadyPosted int
	unverifiable  int
}

// runCommentPass posts deployment comments for control and consoled.
//
// Deployment detection failures are logged rather than returned: a Buildkite
// outage or a missing comment must never turn the status sync into a failure.
// Only comment writes that fail are surfaced as errors.
func (s *Syncer) runCommentPass(ctx context.Context, pd *github.ProjectData, controlSHA string, newlyShipped []github.ProjectItem, logger *slog.Logger) []error {
	if !s.CommentsEnabled || s.Commenter == nil {
		return nil
	}

	var errs []error
	var counts commentCounters

	if s.CommentControl {
		control := deployment{
			Env:       envControl,
			SHA:       controlSHA,
			DeployURL: s.ProdverURL,
			Label:     "prodver",
		}
		// Only newly-shipped items: anything already at Shipped was announced
		// on the run that shipped it (or predates this feature).
		for _, item := range newlyShipped {
			errs = append(errs, s.maybeComment(ctx, item, control, &counts, logger)...)
		}
	}

	if s.CommentConsoled {
		errs = append(errs, s.consoledComments(ctx, pd, &counts, logger)...)
	}

	logger.Info("deployment comment pass complete",
		"posted", counts.posted,
		"skip_not_deployed", counts.notCandidate,
		"skip_before_cutoff", counts.beforeCutoff,
		"skip_duplicate_in_run", counts.alreadyInRun,
		"skip_already_commented", counts.alreadyPosted,
		"skip_unverifiable", counts.unverifiable,
		"suppressed_by_cap", counts.suppressedCap,
		"errors", len(errs),
	)

	return errs
}

// consoledComments checks every board item against the current consoled
// deployment.
//
// Unlike the control pass this deliberately does not skip already-Shipped
// items. Work normally reaches control before consoled, so by the time consoled
// catches up the item is already Shipped; filtering on status would suppress
// almost every consoled comment.
func (s *Syncer) consoledComments(ctx context.Context, pd *github.ProjectData, counts *commentCounters, logger *slog.Logger) []error {
	if s.Consoled == nil {
		return nil
	}

	dep, err := s.Consoled.FetchLatestDeployment(ctx)
	if err != nil {
		if errors.Is(err, buildkite.ErrNoDeployment) {
			logger.Warn("no consoled deployment found, skipping consoled comments", "error", err)
		} else {
			logger.Warn("fetching consoled deployment failed, skipping consoled comments", "error", err)
		}
		return nil
	}

	// A SHA from the wrong repository makes every compare 404, which reads as
	// "not deployed" and would silently never comment. Fail loudly instead.
	if s.CommitChecker != nil {
		exists, err := s.CommitChecker.CommitExists(ctx, s.Org, s.Repo, dep.CommitSHA)
		if err != nil {
			logger.Warn("could not verify consoled SHA, skipping consoled comments", "sha", dep.CommitSHA, "error", err)
			return nil
		}
		if !exists {
			logger.Error("consoled deployment SHA not found in target repo, skipping consoled comments",
				"sha", dep.CommitSHA, "repo", s.Org+"/"+s.Repo, "build", dep.WebURL,
				"hint", "check buildkite.sha_source in config.json")
			return nil
		}
	}

	consoled := deployment{
		Env:       envConsoled,
		SHA:       dep.CommitSHA,
		DeployURL: dep.WebURL,
		Label:     fmt.Sprintf("build #%d", dep.Number),
	}
	logger.Info("fetched consoled deployment", "build", dep.Number, "sha", dep.CommitSHA, "url", dep.WebURL)

	var errs []error
	for _, item := range pd.Items {
		if item.Issue == nil {
			counts.notCandidate++
			continue
		}
		// Apply the cutoff before the containment check, not just inside
		// maybeComment. Boards hold hundreds of closed issues and each check
		// costs a compare API call whose result changes with every deployment.
		if !s.withinCutoff(item.Issue) {
			counts.beforeCutoff++
			continue
		}
		deployed, err := s.containedIn(ctx, item.Issue, consoled.SHA)
		if err != nil {
			errs = append(errs, fmt.Errorf("issue #%d: consoled containment check: %w", item.Issue.Number, err))
			continue
		}
		if !deployed {
			counts.notCandidate++
			continue
		}
		errs = append(errs, s.maybeComment(ctx, item, consoled, counts, logger)...)
	}
	return errs
}

// withinCutoff reports whether the issue closed on or after the configured
// cutoff. This is the backfill guard: without it, enabling comments would
// announce every historical deployment at once.
func (s *Syncer) withinCutoff(issue *github.Issue) bool {
	closedAt, err := time.Parse(time.RFC3339, issue.ClosedAt)
	if err != nil {
		return false
	}
	return !closedAt.Before(s.CommentMinClosedAt)
}

// containedIn reports whether every merged pull request linked to the issue in
// the target repo is included in deployedSHA. It mirrors the shipping pass's
// predicate but never reads or writes item status.
func (s *Syncer) containedIn(ctx context.Context, issue *github.Issue, deployedSHA string) (bool, error) {
	if issue == nil || !issue.Closed || len(issue.ClosingPRs) == 0 {
		return false, nil
	}

	targetRepo := s.Org + "/" + s.Repo
	var targetPRs int
	for _, pr := range issue.ClosingPRs {
		if !pr.Merged {
			return false, nil
		}
		if pr.Repository != targetRepo {
			continue
		}
		targetPRs++

		isAnc, err := s.AncestorChecker.IsAncestor(ctx, s.Org, s.Repo, pr.MergeCommit, deployedSHA)
		if err != nil {
			return false, fmt.Errorf("PR #%d: %w", pr.Number, err)
		}
		if !isAnc {
			return false, nil
		}
	}

	// Don't claim deployment for an issue with no PRs in the target repo.
	return targetPRs > 0, nil
}

// maybeComment posts a deployment comment unless one of the guards applies.
func (s *Syncer) maybeComment(ctx context.Context, item github.ProjectItem, dep deployment, counts *commentCounters, logger *slog.Logger) []error {
	issue := item.Issue
	if issue == nil || !issue.Closed {
		counts.notCandidate++
		return nil
	}

	if !s.withinCutoff(issue) {
		counts.beforeCutoff++
		return nil
	}

	owner, repo, ok := strings.Cut(issue.Repository, "/")
	if !ok || owner == "" || repo == "" {
		counts.unverifiable++
		logger.Warn("skipping comment: cannot parse issue repository", "repository", issue.Repository, "number", issue.Number)
		return nil
	}

	dedupeKey := fmt.Sprintf("%s/%s#%d:%s", owner, repo, issue.Number, dep.Env)
	if s.commented[dedupeKey] {
		counts.alreadyInRun++
		return nil
	}

	if s.CommentMaxPerRun >= 0 && s.commentsThisRun >= s.CommentMaxPerRun {
		counts.suppressedCap++
		return nil
	}

	// Scan existing comments for this environment's marker. On any doubt,
	// fail closed: a duplicate comment cannot be recalled.
	existing, err := s.Commenter.ListIssueComments(ctx, owner, repo, issue.Number)
	if err != nil {
		counts.unverifiable++
		logger.Warn("skipping comment: could not read existing comments",
			"repository", issue.Repository, "number", issue.Number, "error", err)
		return nil
	}
	if hasMarker(existing, dep.Env) {
		counts.alreadyPosted++
		return nil
	}

	issueURL := fmt.Sprintf("https://github.com/%s/%s/issues/%d", owner, repo, issue.Number)

	if s.DryRun {
		logger.Info("would comment (dry-run)",
			"env", dep.Env, "issue", issue.Title, "number", issue.Number,
			"url", issueURL, "sha", dep.SHA, "deployment", dep.DeployURL)
		s.markCommented(dedupeKey)
		counts.posted++
		return nil
	}

	commentURL, err := s.Commenter.CreateIssueComment(ctx, owner, repo, issue.Number, commentBody(dep, s.Org, s.Repo))
	if err != nil {
		return []error{fmt.Errorf("issue #%d: %s comment: %w", issue.Number, dep.Env, err)}
	}

	s.markCommented(dedupeKey)
	counts.posted++
	logger.Info("commented on deployment",
		"env", dep.Env, "issue", issue.Title, "number", issue.Number,
		"sha", dep.SHA, "comment", commentURL)

	s.notify(ctx, DeployEvent{
		Env:         dep.Env,
		IssueRepo:   issue.Repository,
		IssueNumber: issue.Number,
		IssueTitle:  issue.Title,
		IssueURL:    issueURL,
		SHA:         dep.SHA,
		DeployURL:   dep.DeployURL,
	}, logger)

	return nil
}

func (s *Syncer) markCommented(key string) {
	if s.commented == nil {
		s.commented = make(map[string]bool)
	}
	s.commented[key] = true
	s.commentsThisRun++
}

// notify fans a posted comment out to the configured notifiers. Failures are
// warnings: the comment is already the durable record.
func (s *Syncer) notify(ctx context.Context, ev DeployEvent, logger *slog.Logger) {
	for _, n := range s.Notifiers {
		if err := n.NotifyDeployed(ctx, ev); err != nil {
			logger.Warn("deployment notification failed", "env", ev.Env, "number", ev.IssueNumber, "error", err)
		}
	}
}
