// Package buildkite reads deployment builds from the Buildkite REST API.
//
// Unlike prodver, which reports the version currently running on a shard,
// Buildkite reports builds. A "deployment" here is the most recent build on a
// deploy pipeline that matches the configured filters; the commit it deployed
// is resolved from the build via SHASource.
package buildkite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// ErrNoDeployment is returned when no build matches the configured filters.
var ErrNoDeployment = errors.New("no matching buildkite deployment found")

// DeploymentFetcher fetches the most recent deployment for a pipeline.
type DeploymentFetcher interface {
	FetchLatestDeployment(ctx context.Context) (*Deployment, error)
}

// Deployment is a Buildkite build interpreted as a deployment.
type Deployment struct {
	Number     int
	State      string
	Branch     string
	CommitSHA  string // the deployed commit, resolved via SHASource
	WebURL     string
	FinishedAt string
}

// Job is a single job within a build. Only the fields useful for diagnostics
// are decoded.
type Job struct {
	Name    string `json:"name"`
	Label   string `json:"label"`
	State   string `json:"state"`
	Command string `json:"command"`
}

// Build is a Buildkite build.
type Build struct {
	Number     int               `json:"number"`
	State      string            `json:"state"`
	Branch     string            `json:"branch"`
	Commit     string            `json:"commit"`
	Message    string            `json:"message"`
	WebURL     string            `json:"web_url"`
	CreatedAt  string            `json:"created_at"`
	FinishedAt string            `json:"finished_at"`
	MetaData   map[string]string `json:"meta_data"`
	Env        map[string]string `json:"env"`
	Jobs       []Job             `json:"jobs"`
}

// Pipeline is a Buildkite pipeline. Only the fields useful for diagnostics are
// decoded; Repository answers "which repo do build commits belong to?".
type Pipeline struct {
	Name       string `json:"name"`
	Slug       string `json:"slug"`
	WebURL     string `json:"web_url"`
	Repository string `json:"repository"`
}

// SHA source prefixes for Client.SHASource.
const (
	shaSourceCommit   = "commit"
	shaSourceMetaData = "meta_data:"
	shaSourceEnv      = "env:"
)

// Client fetches deployments from the Buildkite REST API.
type Client struct {
	HTTPClient *http.Client
	BaseURL    string // e.g. "https://api.buildkite.com/v2"
	Token      string // API access token with the read_builds scope
	Org        string // organization slug, e.g. "tailscale"
	Pipeline   string // pipeline slug, e.g. "deploy-consoled"

	// Build filters. Empty values are not sent.
	State         string            // e.g. "passed"
	Branch        string            // e.g. "main"
	MetaDataMatch map[string]string // sent as meta_data[key]=value

	// RequireJob, when set, requires a job with this exact name (or label) to
	// have passed. A build's own state is not sufficient evidence of a
	// deployment: a build gated behind a manual block step reports "passed"
	// while the deploy job sits at "blocked" and never ran.
	//
	// Buildkite cannot filter on job state, so this is applied client-side by
	// scanning back through recent builds for the newest one that qualifies.
	RequireJob string
	// ScanLimit is how many builds to scan when RequireJob is set.
	// Defaults to defaultScanLimit.
	ScanLimit int

	// SHASource selects where the deployed commit is read from:
	// "commit" (default), "meta_data:<key>", or "env:<KEY>".
	SHASource string

	// Memoized result. main reuses one Syncer across projects, so without this
	// the same deployment would be fetched once per project.
	cached    *Deployment
	cachedErr error
	fetched   bool
}

// ValidateSHASource reports whether source is a supported SHA source.
// An empty source is valid and means "commit".
func ValidateSHASource(source string) error {
	switch {
	case source == "" || source == shaSourceCommit:
		return nil
	case strings.HasPrefix(source, shaSourceMetaData):
		if strings.TrimPrefix(source, shaSourceMetaData) == "" {
			return fmt.Errorf("sha_source %q: missing meta-data key after %q", source, shaSourceMetaData)
		}
		return nil
	case strings.HasPrefix(source, shaSourceEnv):
		if strings.TrimPrefix(source, shaSourceEnv) == "" {
			return fmt.Errorf("sha_source %q: missing env var name after %q", source, shaSourceEnv)
		}
		return nil
	default:
		return fmt.Errorf("invalid sha_source %q: want %q, %q<key>, or %q<KEY>", source, shaSourceCommit, shaSourceMetaData, shaSourceEnv)
	}
}

// FetchLatestDeployment returns the most recent build matching the configured
// filters, with its deployed commit resolved. The result is memoized for the
// lifetime of the Client. If no build matches, ErrNoDeployment is returned.
func (c *Client) FetchLatestDeployment(ctx context.Context) (*Deployment, error) {
	if c.fetched {
		return c.cached, c.cachedErr
	}
	c.fetched = true
	c.cached, c.cachedErr = c.fetchLatestDeployment(ctx)
	return c.cached, c.cachedErr
}

func (c *Client) fetchLatestDeployment(ctx context.Context) (*Deployment, error) {
	q := url.Values{}
	q.Set("exclude_pipeline", "true")
	if c.RequireJob == "" {
		// Only the newest build matters, and jobs aren't inspected.
		q.Set("per_page", "1")
		q.Set("exclude_jobs", "true")
	} else {
		q.Set("per_page", strconv.Itoa(c.scanLimit()))
	}
	if c.State != "" {
		q.Set("state", c.State)
	}
	if c.Branch != "" {
		q.Set("branch", c.Branch)
	}
	// Buildkite filters on meta-data via bracketed parameter names.
	for _, k := range sortedKeys(c.MetaDataMatch) {
		q.Set("meta_data["+k+"]", c.MetaDataMatch[k])
	}

	var builds []Build
	if err := c.get(ctx, c.buildsPath()+"?"+q.Encode(), &builds); err != nil {
		return nil, err
	}

	// Buildkite returns builds newest first.
	b := c.selectBuild(builds)
	if b == nil {
		return nil, fmt.Errorf("%w: pipeline %s/%s with filters %s (scanned %d builds)",
			ErrNoDeployment, c.Org, c.Pipeline, c.FilterSummary(), len(builds))
	}

	sha, err := resolveSHA(b, c.SHASource)
	if err != nil {
		return nil, fmt.Errorf("build #%d (%s): %w", b.Number, b.WebURL, err)
	}

	return &Deployment{
		Number:     b.Number,
		State:      b.State,
		Branch:     b.Branch,
		CommitSHA:  sha,
		WebURL:     b.WebURL,
		FinishedAt: b.FinishedAt,
	}, nil
}

// selectBuild returns the newest build that qualifies as a deployment, or nil.
func (c *Client) selectBuild(builds []Build) *Build {
	for i := range builds {
		if c.RequireJob == "" || JobPassed(&builds[i], c.RequireJob) {
			return &builds[i]
		}
	}
	return nil
}

// JobPassed reports whether the build has a passed job with the given exact
// name or label. The match is exact: on a deploy pipeline a block step and the
// command it gates often share a name prefix.
func JobPassed(b *Build, jobName string) bool {
	for _, j := range b.Jobs {
		if j.Name != jobName && j.Label != jobName {
			continue
		}
		if j.State == "passed" {
			return true
		}
	}
	return false
}

func (c *Client) scanLimit() int {
	if c.ScanLimit > 0 {
		return c.ScanLimit
	}
	return defaultScanLimit
}

// defaultScanLimit is how far back to look for a build whose deploy job ran.
const defaultScanLimit = 30

// ListRecentBuilds returns the n most recent builds with jobs and env included
// and no filters applied. It exists for the -check-buildkite diagnostic, which
// is how the deploy filters and sha_source are discovered in the first place.
func (c *Client) ListRecentBuilds(ctx context.Context, n int) ([]Build, error) {
	if n <= 0 {
		n = 5
	}
	q := url.Values{}
	q.Set("per_page", strconv.Itoa(n))

	var builds []Build
	if err := c.get(ctx, c.buildsPath()+"?"+q.Encode(), &builds); err != nil {
		return nil, err
	}
	return builds, nil
}

// GetPipeline returns the pipeline's metadata.
func (c *Client) GetPipeline(ctx context.Context) (*Pipeline, error) {
	var p Pipeline
	path := fmt.Sprintf("/organizations/%s/pipelines/%s", url.PathEscape(c.Org), url.PathEscape(c.Pipeline))
	if err := c.get(ctx, path, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

func (c *Client) buildsPath() string {
	return fmt.Sprintf("/organizations/%s/pipelines/%s/builds", url.PathEscape(c.Org), url.PathEscape(c.Pipeline))
}

func (c *Client) get(ctx context.Context, path string, result any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(c.BaseURL, "/")+path, nil)
	if err != nil {
		return fmt.Errorf("creating buildkite request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "application/json")

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetching buildkite %s: %w", path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("buildkite %s returned status %d: %s (check BUILDKITE_API_TOKEN and that it has the read_builds scope for the %s organization)", path, resp.StatusCode, body, c.Org)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("buildkite %s returned status %d: %s", path, resp.StatusCode, body)
	}

	if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
		return fmt.Errorf("decoding buildkite %s response: %w", path, err)
	}
	return nil
}

// resolveSHA extracts the deployed commit from a build according to source.
func resolveSHA(b *Build, source string) (string, error) {
	switch {
	case source == "" || source == shaSourceCommit:
		if b.Commit == "" {
			return "", fmt.Errorf("build has an empty commit")
		}
		return b.Commit, nil

	case strings.HasPrefix(source, shaSourceMetaData):
		key := strings.TrimPrefix(source, shaSourceMetaData)
		if sha := b.MetaData[key]; sha != "" {
			return sha, nil
		}
		return "", fmt.Errorf("no meta-data key %q on build (available: %s)", key, availableKeys(b.MetaData))

	case strings.HasPrefix(source, shaSourceEnv):
		key := strings.TrimPrefix(source, shaSourceEnv)
		if sha := b.Env[key]; sha != "" {
			return sha, nil
		}
		return "", fmt.Errorf("no env var %q on build (available: %s)", key, availableKeys(b.Env))

	default:
		return "", ValidateSHASource(source)
	}
}

func availableKeys(m map[string]string) string {
	if len(m) == 0 {
		return "none"
	}
	return strings.Join(sortedKeys(m), ", ")
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// FilterSummary renders the active filters for logs and error messages.
func (c *Client) FilterSummary() string {
	var parts []string
	if c.State != "" {
		parts = append(parts, "state="+c.State)
	}
	if c.Branch != "" {
		parts = append(parts, "branch="+c.Branch)
	}
	for _, k := range sortedKeys(c.MetaDataMatch) {
		parts = append(parts, "meta_data["+k+"]="+c.MetaDataMatch[k])
	}
	if c.RequireJob != "" {
		parts = append(parts, "require_job="+strconv.Quote(c.RequireJob))
	}
	if len(parts) == 0 {
		return "(none)"
	}
	return strings.Join(parts, " ")
}
