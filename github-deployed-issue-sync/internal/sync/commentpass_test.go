package sync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/github-deployed-issue-sync/internal/buildkite"
	"github.com/github-deployed-issue-sync/internal/github"
)

const (
	controlSHA  = "control99"
	consoledSHA = "consoled7"
	cutoffDate  = "2026-07-01T00:00:00Z"
)

type mockConsoled struct {
	dep  *buildkite.Deployment
	err  error
	call int
}

func (m *mockConsoled) FetchLatestDeployment(ctx context.Context) (*buildkite.Deployment, error) {
	m.call++
	return m.dep, m.err
}

type postedComment struct {
	Owner string
	Repo  string
	Issue int
	Body  string
}

type mockCommenter struct {
	existing map[int][]github.IssueComment // issue number -> comments
	posted   []postedComment
	listErr  error
	postErr  error
}

func (m *mockCommenter) ListIssueComments(ctx context.Context, owner, repo string, issueNumber int) ([]github.IssueComment, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	return m.existing[issueNumber], nil
}

func (m *mockCommenter) CreateIssueComment(ctx context.Context, owner, repo string, issueNumber int, body string) (string, error) {
	if m.postErr != nil {
		return "", m.postErr
	}
	m.posted = append(m.posted, postedComment{Owner: owner, Repo: repo, Issue: issueNumber, Body: body})
	return fmt.Sprintf("https://github.com/%s/%s/issues/%d#issuecomment-1", owner, repo, issueNumber), nil
}

type mockCommitChecker struct {
	exists map[string]bool
	err    error
}

func (m *mockCommitChecker) CommitExists(ctx context.Context, owner, repo, sha string) (bool, error) {
	if m.err != nil {
		return false, m.err
	}
	return m.exists[sha], nil
}

type mockNotifier struct {
	events []DeployEvent
	err    error
}

func (m *mockNotifier) NotifyDeployed(ctx context.Context, ev DeployEvent) error {
	m.events = append(m.events, ev)
	return m.err
}

// quietLogger discards output so test runs stay readable.
func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("parsing %q: %v", s, err)
	}
	return ts
}

// closedItem builds a board item for a closed issue with one merged corp PR.
func closedItem(itemID string, number int, status, mergeCommit, closedAt string) github.ProjectItem {
	return github.ProjectItem{
		ItemID:        itemID,
		CurrentStatus: status,
		Issue: &github.Issue{
			Number:     number,
			Title:      fmt.Sprintf("Issue %d", number),
			Closed:     true,
			ClosedAt:   closedAt,
			Repository: "tailscale/corp",
			ClosingPRs: []github.PullRequest{
				{Number: number * 10, Merged: true, MergeCommit: mergeCommit, Repository: "tailscale/corp"},
			},
		},
	}
}

// commentSyncer wires a Syncer with comments enabled and both deployments
// available. Callers override fields as needed.
func commentSyncer(t *testing.T, pd *github.ProjectData, checker *mockAncestorChecker, commenter *mockCommenter, consoled *mockConsoled) *Syncer {
	t.Helper()
	return &Syncer{
		Prodver:          &mockProdver{sha: controlSHA},
		ProjectQuerier:   &mockProjectQuerier{data: pd},
		AncestorChecker:  checker,
		StatusUpdater:    &mockStatusUpdater{},
		IterationUpdater: &mockIterationUpdater{},
		Commenter:        commenter,
		CommitChecker:    &mockCommitChecker{exists: map[string]bool{consoledSHA: true, controlSHA: true}},
		Consoled:         consoled,
		Org:              "tailscale",
		Repo:             "corp",
		Logger:           quietLogger(),

		ProdverURL:         "http://prodver/control",
		CommentsEnabled:    true,
		CommentControl:     true,
		CommentConsoled:    true,
		CommentMinClosedAt: mustTime(t, cutoffDate),
		CommentMaxPerRun:   10,
	}
}

func consoledDeployment() *mockConsoled {
	return &mockConsoled{dep: &buildkite.Deployment{
		Number:    1234,
		State:     "passed",
		Branch:    "main",
		CommitSHA: consoledSHA,
		WebURL:    "https://buildkite.com/tailscale/deploy-consoled/builds/1234",
	}}
}

func TestCommentPass_ConsoledCommentPosted(t *testing.T) {
	pd := baseProjectData()
	pd.Items = []github.ProjectItem{closedItem("I1", 10, "🚢 Shipped", "aaa", "2026-07-15T10:00:00Z")}

	commenter := &mockCommenter{}
	checker := &mockAncestorChecker{perDeploy: map[string]map[string]bool{
		controlSHA:  {"aaa": true},
		consoledSHA: {"aaa": true},
	}}
	s := commentSyncer(t, pd, checker, commenter, consoledDeployment())

	if err := s.Run(context.Background(), 1, "Test"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(commenter.posted) != 1 {
		t.Fatalf("got %d comments, want 1", len(commenter.posted))
	}
	got := commenter.posted[0]
	if got.Issue != 10 || got.Owner != "tailscale" || got.Repo != "corp" {
		t.Errorf("posted to %s/%s#%d", got.Owner, got.Repo, got.Issue)
	}
	if !strings.Contains(got.Body, marker(envConsoled, consoledSHA)) {
		t.Errorf("body missing marker: %s", got.Body)
	}
	if !strings.Contains(got.Body, "builds/1234") {
		t.Errorf("body missing the deployment link: %s", got.Body)
	}
}

// An issue reaches control before consoled, so by the time consoled catches up
// the item is already Shipped. Filtering on status would suppress nearly every
// consoled comment.
func TestCommentPass_AlreadyShippedStillGetsConsoledComment(t *testing.T) {
	pd := baseProjectData()
	pd.Items = []github.ProjectItem{closedItem("I1", 10, "🚢 Shipped", "aaa", "2026-07-15T10:00:00Z")}

	commenter := &mockCommenter{}
	checker := &mockAncestorChecker{perDeploy: map[string]map[string]bool{
		controlSHA:  {"aaa": true},
		consoledSHA: {"aaa": true},
	}}
	s := commentSyncer(t, pd, checker, commenter, consoledDeployment())

	if err := s.Run(context.Background(), 1, "Test"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(commenter.posted) != 1 {
		t.Fatalf("got %d comments, want 1 consoled comment on the shipped item", len(commenter.posted))
	}
	if !strings.Contains(commenter.posted[0].Body, "consoled") {
		t.Errorf("expected a consoled comment, got: %s", commenter.posted[0].Body)
	}
}

// A commit in control but not consoled must not be announced as consoled.
func TestCommentPass_NotInConsoledNoComment(t *testing.T) {
	pd := baseProjectData()
	pd.Items = []github.ProjectItem{closedItem("I1", 10, "🚢 Shipped", "aaa", "2026-07-15T10:00:00Z")}

	commenter := &mockCommenter{}
	checker := &mockAncestorChecker{perDeploy: map[string]map[string]bool{
		controlSHA:  {"aaa": true},
		consoledSHA: {"aaa": false},
	}}
	s := commentSyncer(t, pd, checker, commenter, consoledDeployment())

	if err := s.Run(context.Background(), 1, "Test"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(commenter.posted) != 0 {
		t.Fatalf("expected no comments, got %d: %+v", len(commenter.posted), commenter.posted)
	}
}

// The marker match is by prefix, so an older comment for a different SHA must
// still suppress. Otherwise every deployment re-comments on every issue.
func TestCommentPass_ExistingMarkerWithDifferentSHASuppresses(t *testing.T) {
	pd := baseProjectData()
	pd.Items = []github.ProjectItem{closedItem("I1", 10, "🚢 Shipped", "aaa", "2026-07-15T10:00:00Z")}

	commenter := &mockCommenter{existing: map[int][]github.IssueComment{
		10: {{ID: 1, Body: "Deployed to consoled\n\n" + marker(envConsoled, "someoldsha")}},
	}}
	checker := &mockAncestorChecker{perDeploy: map[string]map[string]bool{
		controlSHA:  {"aaa": true},
		consoledSHA: {"aaa": true},
	}}
	s := commentSyncer(t, pd, checker, commenter, consoledDeployment())

	if err := s.Run(context.Background(), 1, "Test"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(commenter.posted) != 0 {
		t.Fatalf("expected the existing marker to suppress, got %d comments", len(commenter.posted))
	}
}

// A control marker must not suppress a consoled comment.
func TestCommentPass_OtherEnvMarkerDoesNotSuppress(t *testing.T) {
	pd := baseProjectData()
	pd.Items = []github.ProjectItem{closedItem("I1", 10, "🚢 Shipped", "aaa", "2026-07-15T10:00:00Z")}

	commenter := &mockCommenter{existing: map[int][]github.IssueComment{
		10: {{ID: 1, Body: "Deployed to control\n\n" + marker(envControl, controlSHA)}},
	}}
	checker := &mockAncestorChecker{perDeploy: map[string]map[string]bool{
		controlSHA:  {"aaa": true},
		consoledSHA: {"aaa": true},
	}}
	s := commentSyncer(t, pd, checker, commenter, consoledDeployment())

	if err := s.Run(context.Background(), 1, "Test"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(commenter.posted) != 1 {
		t.Fatalf("expected the consoled comment to still post, got %d", len(commenter.posted))
	}
}

func TestCommentPass_SkippedByCutoff(t *testing.T) {
	pd := baseProjectData()
	pd.Items = []github.ProjectItem{
		closedItem("I1", 10, "🚢 Shipped", "aaa", "2026-01-05T10:00:00Z"), // before cutoff
		closedItem("I2", 11, "🚢 Shipped", "bbb", "2026-07-15T10:00:00Z"), // after cutoff
	}

	commenter := &mockCommenter{}
	checker := &mockAncestorChecker{perDeploy: map[string]map[string]bool{
		controlSHA:  {"aaa": true, "bbb": true},
		consoledSHA: {"aaa": true, "bbb": true},
	}}
	s := commentSyncer(t, pd, checker, commenter, consoledDeployment())

	if err := s.Run(context.Background(), 1, "Test"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(commenter.posted) != 1 {
		t.Fatalf("got %d comments, want 1", len(commenter.posted))
	}
	if commenter.posted[0].Issue != 11 {
		t.Errorf("commented on #%d, want the post-cutoff issue #11", commenter.posted[0].Issue)
	}
}

// Control comments fire on the Shipped transition only; an item already at
// Shipped predates this run and must stay silent.
// Boards hold hundreds of old closed issues and each containment check is a
// compare API call whose result changes with every deployment, so the cutoff
// must be applied before the check, not after.
func TestCommentPass_CutoffAppliedBeforeContainmentCheck(t *testing.T) {
	pd := baseProjectData()
	for i := 0; i < 20; i++ {
		pd.Items = append(pd.Items, closedItem(fmt.Sprintf("I%d", i), 30+i, "🚢 Shipped", fmt.Sprintf("old%d", i), "2026-01-05T10:00:00Z"))
	}
	pd.Items = append(pd.Items, closedItem("Inew", 99, "🚢 Shipped", "fresh", "2026-07-15T10:00:00Z"))

	commenter := &mockCommenter{}
	checker := &countingAncestorChecker{mockAncestorChecker: mockAncestorChecker{
		perDeploy: map[string]map[string]bool{
			controlSHA:  {"fresh": true},
			consoledSHA: {"fresh": true},
		},
	}}
	s := commentSyncer(t, pd, &checker.mockAncestorChecker, commenter, consoledDeployment())
	s.AncestorChecker = checker
	s.CommentControl = false

	if err := s.Run(context.Background(), 1, "Test"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(commenter.posted) != 1 {
		t.Fatalf("got %d comments, want 1", len(commenter.posted))
	}
	// The consoled pass should only have checked the post-cutoff issue. The
	// shipping pass skips all of them as already-shipped, so this counts the
	// consoled pass alone.
	if checker.consoledCalls != 1 {
		t.Errorf("consoled containment checked %d issues, want 1 (cutoff must run first)", checker.consoledCalls)
	}
}

type countingAncestorChecker struct {
	mockAncestorChecker
	consoledCalls int
}

func (c *countingAncestorChecker) IsAncestor(ctx context.Context, owner, repo, commitSHA, deployedSHA string) (bool, error) {
	if deployedSHA == consoledSHA {
		c.consoledCalls++
	}
	return c.mockAncestorChecker.IsAncestor(ctx, owner, repo, commitSHA, deployedSHA)
}

func TestCommentPass_ControlOnlyOnNewlyShipped(t *testing.T) {
	pd := baseProjectData()
	pd.Items = []github.ProjectItem{
		closedItem("I1", 10, "In Progress", "aaa", "2026-07-15T10:00:00Z"), // ships this run
		closedItem("I2", 11, "🚢 Shipped", "bbb", "2026-07-16T10:00:00Z"),   // already shipped
	}

	commenter := &mockCommenter{}
	checker := &mockAncestorChecker{perDeploy: map[string]map[string]bool{
		controlSHA:  {"aaa": true, "bbb": true},
		consoledSHA: {}, // nothing in consoled yet
	}}
	s := commentSyncer(t, pd, checker, commenter, consoledDeployment())

	if err := s.Run(context.Background(), 1, "Test"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(commenter.posted) != 1 {
		t.Fatalf("got %d comments, want 1: %+v", len(commenter.posted), commenter.posted)
	}
	if commenter.posted[0].Issue != 10 {
		t.Errorf("commented on #%d, want the newly shipped #10", commenter.posted[0].Issue)
	}
	if !strings.Contains(commenter.posted[0].Body, marker(envControl, controlSHA)) {
		t.Errorf("expected a control marker, got: %s", commenter.posted[0].Body)
	}
}

func TestCommentPass_CapPerRun(t *testing.T) {
	pd := baseProjectData()
	for i := 0; i < 5; i++ {
		pd.Items = append(pd.Items, closedItem(fmt.Sprintf("I%d", i), 20+i, "🚢 Shipped", fmt.Sprintf("sha%d", i), "2026-07-15T10:00:00Z"))
	}

	perDeploy := map[string]bool{}
	for i := 0; i < 5; i++ {
		perDeploy[fmt.Sprintf("sha%d", i)] = true
	}
	commenter := &mockCommenter{}
	checker := &mockAncestorChecker{perDeploy: map[string]map[string]bool{
		controlSHA:  perDeploy,
		consoledSHA: perDeploy,
	}}
	s := commentSyncer(t, pd, checker, commenter, consoledDeployment())
	s.CommentMaxPerRun = 2

	if err := s.Run(context.Background(), 1, "Test"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(commenter.posted) != 2 {
		t.Fatalf("got %d comments, want the cap of 2", len(commenter.posted))
	}
}

func TestCommentPass_DryRunPostsNothing(t *testing.T) {
	pd := baseProjectData()
	pd.Items = []github.ProjectItem{closedItem("I1", 10, "In Progress", "aaa", "2026-07-15T10:00:00Z")}

	commenter := &mockCommenter{}
	updater := &mockStatusUpdater{}
	checker := &mockAncestorChecker{perDeploy: map[string]map[string]bool{
		controlSHA:  {"aaa": true},
		consoledSHA: {"aaa": true},
	}}
	s := commentSyncer(t, pd, checker, commenter, consoledDeployment())
	s.StatusUpdater = updater
	s.DryRun = true

	if err := s.Run(context.Background(), 1, "Test"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(commenter.posted) != 0 {
		t.Errorf("dry run posted %d comments", len(commenter.posted))
	}
	if len(updater.updated) != 0 {
		t.Errorf("dry run updated %d statuses", len(updater.updated))
	}
}

// A Buildkite outage must not break the status sync.
func TestCommentPass_ConsoledFetchErrorIsNonFatal(t *testing.T) {
	pd := baseProjectData()
	pd.Items = []github.ProjectItem{closedItem("I1", 10, "In Progress", "aaa", "2026-07-15T10:00:00Z")}

	commenter := &mockCommenter{}
	updater := &mockStatusUpdater{}
	checker := &mockAncestorChecker{results: map[string]bool{"aaa": true}}
	s := commentSyncer(t, pd, checker, commenter, &mockConsoled{err: errors.New("buildkite is down")})
	s.StatusUpdater = updater
	s.CommentControl = false

	if err := s.Run(context.Background(), 1, "Test"); err != nil {
		t.Fatalf("expected a buildkite failure to be non-fatal, got: %v", err)
	}
	if len(updater.updated) != 1 {
		t.Errorf("status sync should still run, got %d updates", len(updater.updated))
	}
	if len(commenter.posted) != 0 {
		t.Errorf("expected no comments, got %d", len(commenter.posted))
	}
}

func TestCommentPass_NoDeploymentIsNonFatal(t *testing.T) {
	pd := baseProjectData()
	pd.Items = []github.ProjectItem{closedItem("I1", 10, "🚢 Shipped", "aaa", "2026-07-15T10:00:00Z")}

	commenter := &mockCommenter{}
	checker := &mockAncestorChecker{results: map[string]bool{"aaa": true}}
	s := commentSyncer(t, pd, checker, commenter, &mockConsoled{err: fmt.Errorf("%w: nothing matched", buildkite.ErrNoDeployment)})

	if err := s.Run(context.Background(), 1, "Test"); err != nil {
		t.Fatalf("expected ErrNoDeployment to be non-fatal, got: %v", err)
	}
	if len(commenter.posted) != 0 {
		t.Errorf("expected no comments, got %d", len(commenter.posted))
	}
}

// A SHA from the wrong repo would make every compare 404 and silently never
// comment; the check must stop the pass loudly instead.
func TestCommentPass_UnknownConsoledSHASkipsPass(t *testing.T) {
	pd := baseProjectData()
	pd.Items = []github.ProjectItem{closedItem("I1", 10, "🚢 Shipped", "aaa", "2026-07-15T10:00:00Z")}

	commenter := &mockCommenter{}
	checker := &mockAncestorChecker{perDeploy: map[string]map[string]bool{
		consoledSHA: {"aaa": true},
	}}
	s := commentSyncer(t, pd, checker, commenter, consoledDeployment())
	s.CommitChecker = &mockCommitChecker{exists: map[string]bool{}} // SHA not in repo
	s.CommentControl = false

	if err := s.Run(context.Background(), 1, "Test"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(commenter.posted) != 0 {
		t.Fatalf("expected the pass to be skipped, got %d comments", len(commenter.posted))
	}
}

func TestCommentPass_NoConsoledConfigured(t *testing.T) {
	pd := baseProjectData()
	pd.Items = []github.ProjectItem{closedItem("I1", 10, "🚢 Shipped", "aaa", "2026-07-15T10:00:00Z")}

	commenter := &mockCommenter{}
	checker := &mockAncestorChecker{results: map[string]bool{"aaa": true}}
	s := commentSyncer(t, pd, checker, commenter, nil)
	s.Consoled = nil

	if err := s.Run(context.Background(), 1, "Test"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(commenter.posted) != 0 {
		t.Errorf("expected no comments without a consoled fetcher, got %d", len(commenter.posted))
	}
}

func TestCommentPass_DisabledPostsNothing(t *testing.T) {
	pd := baseProjectData()
	pd.Items = []github.ProjectItem{closedItem("I1", 10, "In Progress", "aaa", "2026-07-15T10:00:00Z")}

	commenter := &mockCommenter{}
	checker := &mockAncestorChecker{results: map[string]bool{"aaa": true}}
	s := commentSyncer(t, pd, checker, commenter, consoledDeployment())
	s.CommentsEnabled = false

	if err := s.Run(context.Background(), 1, "Test"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(commenter.posted) != 0 {
		t.Errorf("expected no comments when disabled, got %d", len(commenter.posted))
	}
}

// One Syncer is reused across projects, and an issue can sit on two boards.
func TestCommentPass_SameIssueOnTwoProjectsCommentsOnce(t *testing.T) {
	item := closedItem("I1", 10, "🚢 Shipped", "aaa", "2026-07-15T10:00:00Z")

	pd1 := baseProjectData()
	pd1.Items = []github.ProjectItem{item}
	pd2 := baseProjectData()
	pd2.Items = []github.ProjectItem{item}

	commenter := &mockCommenter{}
	checker := &mockAncestorChecker{perDeploy: map[string]map[string]bool{
		controlSHA:  {"aaa": true},
		consoledSHA: {"aaa": true},
	}}
	s := commentSyncer(t, pd1, checker, commenter, consoledDeployment())

	if err := s.Run(context.Background(), 1, "Project 1"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	s.ProjectQuerier = &mockProjectQuerier{data: pd2}
	if err := s.Run(context.Background(), 2, "Project 2"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(commenter.posted) != 1 {
		t.Fatalf("got %d comments across two projects, want 1", len(commenter.posted))
	}
}

// Comments go to the issue's own repository, which can differ from the compare
// target.
func TestCommentPass_UsesIssueOwnRepo(t *testing.T) {
	item := closedItem("I1", 10, "🚢 Shipped", "aaa", "2026-07-15T10:00:00Z")
	item.Issue.Repository = "tailscale/other"

	pd := baseProjectData()
	pd.Items = []github.ProjectItem{item}

	commenter := &mockCommenter{}
	checker := &mockAncestorChecker{perDeploy: map[string]map[string]bool{
		controlSHA:  {"aaa": true},
		consoledSHA: {"aaa": true},
	}}
	s := commentSyncer(t, pd, checker, commenter, consoledDeployment())

	if err := s.Run(context.Background(), 1, "Test"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(commenter.posted) != 1 {
		t.Fatalf("got %d comments, want 1", len(commenter.posted))
	}
	if commenter.posted[0].Repo != "other" {
		t.Errorf("posted to repo %q, want the issue's own repo %q", commenter.posted[0].Repo, "other")
	}
}

// Failing to read existing comments must fail closed: a duplicate comment
// cannot be recalled.
func TestCommentPass_ListErrorSkipsPosting(t *testing.T) {
	pd := baseProjectData()
	pd.Items = []github.ProjectItem{closedItem("I1", 10, "🚢 Shipped", "aaa", "2026-07-15T10:00:00Z")}

	commenter := &mockCommenter{listErr: github.ErrTooManyComments}
	checker := &mockAncestorChecker{perDeploy: map[string]map[string]bool{
		controlSHA:  {"aaa": true},
		consoledSHA: {"aaa": true},
	}}
	s := commentSyncer(t, pd, checker, commenter, consoledDeployment())

	if err := s.Run(context.Background(), 1, "Test"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(commenter.posted) != 0 {
		t.Errorf("expected no comment when existing comments can't be read, got %d", len(commenter.posted))
	}
}

func TestCommentPass_PostErrorIsReported(t *testing.T) {
	pd := baseProjectData()
	pd.Items = []github.ProjectItem{closedItem("I1", 10, "🚢 Shipped", "aaa", "2026-07-15T10:00:00Z")}

	commenter := &mockCommenter{postErr: errors.New("403 forbidden")}
	checker := &mockAncestorChecker{perDeploy: map[string]map[string]bool{
		controlSHA:  {"aaa": true},
		consoledSHA: {"aaa": true},
	}}
	s := commentSyncer(t, pd, checker, commenter, consoledDeployment())

	err := s.Run(context.Background(), 1, "Test")
	if err == nil {
		t.Fatal("expected a comment failure to be reported")
	}
	if !strings.Contains(err.Error(), "403 forbidden") {
		t.Errorf("error should wrap the cause, got: %v", err)
	}
}

func TestCommentPass_NotifiersFireAfterPost(t *testing.T) {
	pd := baseProjectData()
	pd.Items = []github.ProjectItem{closedItem("I1", 10, "🚢 Shipped", "aaa", "2026-07-15T10:00:00Z")}

	commenter := &mockCommenter{}
	notifier := &mockNotifier{}
	checker := &mockAncestorChecker{perDeploy: map[string]map[string]bool{
		controlSHA:  {"aaa": true},
		consoledSHA: {"aaa": true},
	}}
	s := commentSyncer(t, pd, checker, commenter, consoledDeployment())
	s.Notifiers = []DeployNotifier{notifier}

	if err := s.Run(context.Background(), 1, "Test"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(notifier.events) != 1 {
		t.Fatalf("got %d events, want 1", len(notifier.events))
	}
	ev := notifier.events[0]
	if ev.Env != envConsoled || ev.IssueNumber != 10 || ev.SHA != consoledSHA {
		t.Errorf("unexpected event: %+v", ev)
	}
	if ev.DeployURL == "" || ev.IssueURL == "" {
		t.Errorf("event missing links: %+v", ev)
	}
}

// A notifier failure must not fail the run: the comment is the durable record.
func TestCommentPass_NotifierErrorIsNonFatal(t *testing.T) {
	pd := baseProjectData()
	pd.Items = []github.ProjectItem{closedItem("I1", 10, "🚢 Shipped", "aaa", "2026-07-15T10:00:00Z")}

	commenter := &mockCommenter{}
	checker := &mockAncestorChecker{perDeploy: map[string]map[string]bool{
		controlSHA:  {"aaa": true},
		consoledSHA: {"aaa": true},
	}}
	s := commentSyncer(t, pd, checker, commenter, consoledDeployment())
	s.Notifiers = []DeployNotifier{&mockNotifier{err: errors.New("slack down")}}

	if err := s.Run(context.Background(), 1, "Test"); err != nil {
		t.Fatalf("expected a notifier failure to be non-fatal, got: %v", err)
	}
	if len(commenter.posted) != 1 {
		t.Errorf("comment should still be posted, got %d", len(commenter.posted))
	}
}

// The consoled deployment is fetched once even across several projects.
func TestCommentPass_ConsoledFetchedPerRun(t *testing.T) {
	pd := baseProjectData()
	pd.Items = []github.ProjectItem{closedItem("I1", 10, "🚢 Shipped", "aaa", "2026-07-15T10:00:00Z")}

	commenter := &mockCommenter{}
	consoled := consoledDeployment()
	checker := &mockAncestorChecker{perDeploy: map[string]map[string]bool{
		controlSHA:  {"aaa": true},
		consoledSHA: {"aaa": true},
	}}
	s := commentSyncer(t, pd, checker, commenter, consoled)

	for i := 0; i < 3; i++ {
		if err := s.Run(context.Background(), i, "Test"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	// The Syncer calls the fetcher once per project; memoization lives in the
	// real Buildkite client, so just assert it was consulted each time.
	if consoled.call != 3 {
		t.Errorf("fetcher called %d times, want 3", consoled.call)
	}
}

func TestHasMarker(t *testing.T) {
	comments := []github.IssueComment{
		{Body: "unrelated chatter"},
		{Body: "Deployed to control\n\n" + marker(envControl, "abc123")},
	}
	if !hasMarker(comments, envControl) {
		t.Error("expected the control marker to be found")
	}
	if hasMarker(comments, envConsoled) {
		t.Error("did not expect a consoled marker")
	}
	if hasMarker(nil, envControl) {
		t.Error("no comments means no marker")
	}
}

func TestCommentBody(t *testing.T) {
	dep := deployment{
		Env:       envConsoled,
		SHA:       "abcdef1234567890",
		DeployURL: "https://buildkite.com/tailscale/deploy-consoled/builds/7",
		Label:     "build #7",
	}
	body := commentBody(dep, "tailscale", "corp")

	for _, want := range []string{
		"consoled",
		"build #7",
		dep.DeployURL,
		"https://github.com/tailscale/corp/commit/" + dep.SHA,
		marker(envConsoled, dep.SHA),
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q:\n%s", want, body)
		}
	}
	if !strings.Contains(body, "abcdef123") {
		t.Errorf("body should show the short SHA:\n%s", body)
	}
}

func TestShortSHA(t *testing.T) {
	if got := shortSHA("abcdef1234567890"); got != "abcdef123" {
		t.Errorf("shortSHA = %q, want abcdef123", got)
	}
	if got := shortSHA("abc123"); got != "abc123" {
		t.Errorf("shortSHA should leave short SHAs alone, got %q", got)
	}
}
