package buildkite

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const buildsPath = "/organizations/tailscale/pipelines/deploy-consoled/builds"

// twoBuilds is a response with the newest build first, as Buildkite returns.
const twoBuilds = `[
  {
    "number": 42,
    "state": "passed",
    "branch": "main",
    "commit": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
    "web_url": "https://buildkite.com/tailscale/deploy-consoled/builds/42",
    "finished_at": "2026-08-01T12:00:00Z",
    "meta_data": {"corp_sha": "bbbbbbbbb", "deploy_env": "prod"},
    "env": {"CORP_SHA": "ccccccccc"}
  },
  {
    "number": 41,
    "state": "passed",
    "branch": "main",
    "commit": "dddddddddddddddddddddddddddddddddddddddd",
    "web_url": "https://buildkite.com/tailscale/deploy-consoled/builds/41",
    "finished_at": "2026-07-31T12:00:00Z",
    "meta_data": {},
    "env": {}
  }
]`

func testClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &Client{
		HTTPClient: srv.Client(),
		BaseURL:    srv.URL,
		Token:      "test-token",
		Org:        "tailscale",
		Pipeline:   "deploy-consoled",
	}
}

func TestFetchLatestDeployment_SelectsNewestAndSendsFilters(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != buildsPath {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("unexpected auth header: %s", got)
		}
		q := r.URL.Query()
		if got := q.Get("state"); got != "passed" {
			t.Errorf("state = %q, want passed", got)
		}
		if got := q.Get("branch"); got != "main" {
			t.Errorf("branch = %q, want main", got)
		}
		if got := q.Get("meta_data[deploy_env]"); got != "prod" {
			t.Errorf("meta_data[deploy_env] = %q, want prod", got)
		}
		w.Write([]byte(twoBuilds))
	})
	c.State = "passed"
	c.Branch = "main"
	c.MetaDataMatch = map[string]string{"deploy_env": "prod"}

	dep, err := c.FetchLatestDeployment(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if dep.Number != 42 {
		t.Errorf("build number = %d, want 42", dep.Number)
	}
	if dep.CommitSHA != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Errorf("commit = %s, want the build commit", dep.CommitSHA)
	}
	if dep.WebURL != "https://buildkite.com/tailscale/deploy-consoled/builds/42" {
		t.Errorf("web url = %s", dep.WebURL)
	}
}

func TestFetchLatestDeployment_SHASourceMetaData(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(twoBuilds))
	})
	c.SHASource = "meta_data:corp_sha"

	dep, err := c.FetchLatestDeployment(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if dep.CommitSHA != "bbbbbbbbb" {
		t.Errorf("commit = %s, want bbbbbbbbb", dep.CommitSHA)
	}
}

func TestFetchLatestDeployment_SHASourceEnv(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(twoBuilds))
	})
	c.SHASource = "env:CORP_SHA"

	dep, err := c.FetchLatestDeployment(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if dep.CommitSHA != "ccccccccc" {
		t.Errorf("commit = %s, want ccccccccc", dep.CommitSHA)
	}
}

func TestFetchLatestDeployment_MissingSHAKeyNamesAvailableKeys(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(twoBuilds))
	})
	c.SHASource = "meta_data:nope"

	_, err := c.FetchLatestDeployment(context.Background())
	if err == nil {
		t.Fatal("expected an error")
	}
	// The error is the operator's only guide to fixing sha_source.
	if !strings.Contains(err.Error(), "corp_sha") || !strings.Contains(err.Error(), "deploy_env") {
		t.Errorf("error should list the available keys, got: %v", err)
	}
}

func TestFetchLatestDeployment_NoBuilds(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`[]`))
	})
	c.State = "passed"

	_, err := c.FetchLatestDeployment(context.Background())
	if !errors.Is(err, ErrNoDeployment) {
		t.Fatalf("expected ErrNoDeployment, got %v", err)
	}
	if !strings.Contains(err.Error(), "state=passed") {
		t.Errorf("error should describe the filters used, got: %v", err)
	}
}

func TestFetchLatestDeployment_Unauthorized(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"message":"Authentication required"}`))
	})

	_, err := c.FetchLatestDeployment(context.Background())
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "BUILDKITE_API_TOKEN") || !strings.Contains(err.Error(), "read_builds") {
		t.Errorf("error should name the token and scope, got: %v", err)
	}
}

func TestFetchLatestDeployment_Memoized(t *testing.T) {
	var requests int
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Write([]byte(twoBuilds))
	})

	for i := 0; i < 3; i++ {
		if _, err := c.FetchLatestDeployment(context.Background()); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if requests != 1 {
		t.Errorf("expected 1 request, got %d", requests)
	}
}

func TestFetchLatestDeployment_MemoizesErrors(t *testing.T) {
	var requests int
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Write([]byte(`[]`))
	})

	for i := 0; i < 3; i++ {
		if _, err := c.FetchLatestDeployment(context.Background()); !errors.Is(err, ErrNoDeployment) {
			t.Fatalf("expected ErrNoDeployment, got %v", err)
		}
	}
	if requests != 1 {
		t.Errorf("expected the failure to be memoized, got %d requests", requests)
	}
}

func TestListRecentBuilds_NoFilters(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("per_page") != "10" {
			t.Errorf("per_page = %q, want 10", q.Get("per_page"))
		}
		// The diagnostic must show unfiltered reality.
		if q.Get("state") != "" || q.Get("branch") != "" {
			t.Errorf("expected no filters, got %v", q)
		}
		w.Write([]byte(twoBuilds))
	})
	c.State = "passed"
	c.Branch = "main"

	builds, err := c.ListRecentBuilds(context.Background(), 10)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(builds) != 2 {
		t.Fatalf("got %d builds, want 2", len(builds))
	}
	if builds[0].MetaData["corp_sha"] != "bbbbbbbbb" {
		t.Errorf("meta_data not decoded: %v", builds[0].MetaData)
	}
}

func TestGetPipeline(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/organizations/tailscale/pipelines/deploy-consoled" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		w.Write([]byte(`{"name":"Deploy consoled","slug":"deploy-consoled","repository":"git@github.com:tailscale/corp.git"}`))
	})

	p, err := c.GetPipeline(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.Repository != "git@github.com:tailscale/corp.git" {
		t.Errorf("repository = %s", p.Repository)
	}
}

// jobBuilds mirrors the real deploy-consoled pipeline: a build can report
// "passed" while the deploy job sits behind an unreleased manual block.
const jobBuilds = `[
  {
    "number": 19,
    "state": "passed",
    "branch": "main",
    "commit": "blockedcommit",
    "web_url": "https://buildkite.com/tailscale/deploy-consoled/builds/19",
    "jobs": [
      {"name": "Post tailcontrol version report", "state": "passed"},
      {"name": "Deploy consoled after confirming control", "state": "blocked"},
      {"name": "Deploy consoled", "state": "blocked"}
    ]
  },
  {
    "number": 18,
    "state": "passed",
    "branch": "main",
    "commit": "deployedcommit",
    "web_url": "https://buildkite.com/tailscale/deploy-consoled/builds/18",
    "jobs": [
      {"name": "Post tailcontrol version report", "state": "passed"},
      {"name": "Deploy consoled after confirming control", "state": "unblocked"},
      {"name": "Deploy consoled", "state": "passed"}
    ]
  }
]`

// A build gated behind an unreleased block reports "passed" but never deployed;
// selecting it would announce a deployment that did not happen.
func TestFetchLatestDeployment_RequireJobSkipsBlockedBuild(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		// Jobs must be included, and more than one build fetched, to scan back.
		if q.Get("exclude_jobs") == "true" {
			t.Error("jobs must not be excluded when require_job is set")
		}
		if q.Get("per_page") == "1" {
			t.Error("must fetch more than one build to scan back past blocked ones")
		}
		w.Write([]byte(jobBuilds))
	})
	c.RequireJob = "Deploy consoled"

	dep, err := c.FetchLatestDeployment(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if dep.Number != 18 {
		t.Errorf("selected build #%d, want #18 (#19 passed but never deployed)", dep.Number)
	}
	if dep.CommitSHA != "deployedcommit" {
		t.Errorf("commit = %s", dep.CommitSHA)
	}
}

// Exact match matters: the block step and the command it gates share a prefix.
func TestJobPassed_ExactNameMatch(t *testing.T) {
	b := Build{Jobs: []Job{
		{Name: "Deploy consoled after confirming control", State: "unblocked"},
		{Name: "Deploy consoled", State: "blocked"},
	}}
	if JobPassed(&b, "Deploy consoled") {
		t.Error("the blocked deploy job must not count as passed")
	}

	b.Jobs[1].State = "passed"
	if !JobPassed(&b, "Deploy consoled") {
		t.Error("expected the passed deploy job to match")
	}
	if JobPassed(&b, "Deploy") {
		t.Error("prefix must not match")
	}
}

func TestJobPassed_MatchesLabel(t *testing.T) {
	b := Build{Jobs: []Job{{Label: "Deploy consoled", State: "passed"}}}
	if !JobPassed(&b, "Deploy consoled") {
		t.Error("expected a label match")
	}
}

func TestFetchLatestDeployment_RequireJobNeverPassed(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`[{"number":19,"state":"passed","commit":"x","jobs":[{"name":"Deploy consoled","state":"blocked"}]}]`))
	})
	c.RequireJob = "Deploy consoled"

	_, err := c.FetchLatestDeployment(context.Background())
	if !errors.Is(err, ErrNoDeployment) {
		t.Fatalf("expected ErrNoDeployment, got %v", err)
	}
	if !strings.Contains(err.Error(), "require_job") {
		t.Errorf("error should name the filter that excluded everything, got: %v", err)
	}
}

func TestFetchLatestDeployment_ScanLimit(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("per_page"); got != "7" {
			t.Errorf("per_page = %q, want 7", got)
		}
		w.Write([]byte(jobBuilds))
	})
	c.RequireJob = "Deploy consoled"
	c.ScanLimit = 7

	if _, err := c.FetchLatestDeployment(context.Background()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateSHASource(t *testing.T) {
	tests := []struct {
		source  string
		wantErr bool
	}{
		{"", false},
		{"commit", false},
		{"meta_data:corp_sha", false},
		{"env:CORP_SHA", false},
		{"meta_data:", true},
		{"env:", true},
		{"nonsense", true},
	}
	for _, tt := range tests {
		err := ValidateSHASource(tt.source)
		if (err != nil) != tt.wantErr {
			t.Errorf("ValidateSHASource(%q) error = %v, wantErr %t", tt.source, err, tt.wantErr)
		}
	}
}
