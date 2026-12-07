package github

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGetProjectItems(t *testing.T) {
	response := `{"data":{"organization":{"projectV2":{
		"id":"PVT_123",
		"statusField":{"id":"PVTSSF_status","options":[{"id":"opt_todo","name":"Todo"},{"id":"opt_shipped","name":"🚢 Shipped"}]},
		"iterationField":{"id":"PVTIF_iter","configuration":{
			"iterations":[{"id":"iter_1","title":"Sprint 1","startDate":"2026-04-14","duration":14}],
			"completedIterations":[{"id":"iter_0","title":"Sprint 0","startDate":"2026-03-31","duration":14}]
		}},
		"items":{"totalCount":1,"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{
			"id":"PVTI_item1",
			"statusValue":{"name":"Todo"},
			"iterationValue":{"iterationId":""},
			"content":{
				"number":42,"title":"Fix the thing","state":"CLOSED","closedAt":"2026-04-15T10:30:00Z",
				"repository":{"nameWithOwner":"tailscale/corp"},
				"timelineItems":{"nodes":[{
					"__typename":"CrossReferencedEvent",
					"willCloseTarget":true,
					"source":{"number":100,"merged":true,"mergeCommit":{"oid":"abc123"},"repository":{"nameWithOwner":"tailscale/corp"}}
				}]}
			}
		}]}
	}}}}`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("missing or wrong auth header")
		}
		w.Write([]byte(response))
	}))
	defer srv.Close()

	c := &Client{
		HTTPClient:    srv.Client(),
		Token:      "test-token",
		GraphQLURL: srv.URL,
		Org:        "tailscale",
	}

	pd, err := c.GetProjectItems(context.Background(), 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if pd.ProjectID != "PVT_123" {
		t.Errorf("got project ID %q, want %q", pd.ProjectID, "PVT_123")
	}
	if pd.StatusFieldID != "PVTSSF_status" {
		t.Errorf("got field ID %q, want %q", pd.StatusFieldID, "PVTSSF_status")
	}
	if pd.ShippedOptionID != "opt_shipped" {
		t.Errorf("got shipped option ID %q, want %q", pd.ShippedOptionID, "opt_shipped")
	}
	if len(pd.Items) != 1 {
		t.Fatalf("got %d items, want 1", len(pd.Items))
	}
	item := pd.Items[0]
	if item.Issue == nil {
		t.Fatal("expected issue, got nil")
	}
	if item.Issue.Number != 42 {
		t.Errorf("got issue #%d, want #42", item.Issue.Number)
	}
	if len(item.Issue.ClosingPRs) != 1 {
		t.Fatalf("got %d PRs, want 1", len(item.Issue.ClosingPRs))
	}
	pr := item.Issue.ClosingPRs[0]
	if !pr.Merged || pr.MergeCommit != "abc123" {
		t.Errorf("got PR merged=%v commit=%q, want merged=true commit=abc123", pr.Merged, pr.MergeCommit)
	}
	if pd.IterationFieldID != "PVTIF_iter" {
		t.Errorf("got iteration field ID %q, want %q", pd.IterationFieldID, "PVTIF_iter")
	}
	if len(pd.Iterations) != 2 {
		t.Fatalf("got %d iterations, want 2", len(pd.Iterations))
	}
	if pd.Iterations[0].Title != "Sprint 1" {
		t.Errorf("got iteration 0 title %q, want %q", pd.Iterations[0].Title, "Sprint 1")
	}
	if !item.Issue.Closed || item.Issue.ClosedAt != "2026-04-15T10:30:00Z" {
		t.Errorf("got closed=%v closedAt=%q", item.Issue.Closed, item.Issue.ClosedAt)
	}
}

func TestGetProjectItems_GraphQLError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"errors":[{"message":"Not found"}]}`))
	}))
	defer srv.Close()

	c := &Client{
		HTTPClient:    srv.Client(),
		Token:      "test-token",
		GraphQLURL: srv.URL,
		Org:        "tailscale",
	}

	_, err := c.GetProjectItems(context.Background(), 1)
	if err == nil {
		t.Fatal("expected error for GraphQL error response")
	}
}

func TestGetProjectItems_Pagination(t *testing.T) {
	page := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		page++

		if page == 1 {
			// First page — has next page.
			resp := `{"data":{"organization":{"projectV2":{"id":"PVT_1","statusField":{"id":"F1","options":[{"id":"O1","name":"🚢 Shipped"}]},"iterationField":{"id":"IF1","configuration":{"iterations":[],"completedIterations":[]}},"items":{"totalCount":2,"pageInfo":{"hasNextPage":true,"endCursor":"cursor1"},"nodes":[{"id":"I1","statusValue":{"name":"Todo"},"iterationValue":{},"content":{"number":1,"title":"Issue 1","state":"OPEN","repository":{"nameWithOwner":"tailscale/corp"},"timelineItems":{"nodes":[]}}}]}}}}}`
			w.Write([]byte(resp))
		} else {
			// Verify cursor was passed.
			if !strings.Contains(string(body), "cursor1") {
				t.Error("expected cursor1 in second request")
			}
			resp := `{"data":{"organization":{"projectV2":{"id":"PVT_1","statusField":{"id":"F1","options":[{"id":"O1","name":"🚢 Shipped"}]},"iterationField":{"id":"IF1","configuration":{"iterations":[],"completedIterations":[]}},"items":{"totalCount":2,"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"id":"I2","statusValue":{"name":"Todo"},"iterationValue":{},"content":{"number":2,"title":"Issue 2","state":"OPEN","repository":{"nameWithOwner":"tailscale/corp"},"timelineItems":{"nodes":[]}}}]}}}}}`
			w.Write([]byte(resp))
		}
	}))
	defer srv.Close()

	c := &Client{
		HTTPClient:    srv.Client(),
		Token:      "test-token",
		GraphQLURL: srv.URL,
		Org:        "tailscale",
	}

	pd, err := c.GetProjectItems(context.Background(), 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(pd.Items) != 2 {
		t.Errorf("got %d items, want 2", len(pd.Items))
	}
	if page != 2 {
		t.Errorf("expected 2 pages fetched, got %d", page)
	}
}

func TestIsAncestor_Behind(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/tailscale/corp/compare/def...abc" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		w.Write([]byte(`{"status":"behind"}`))
	}))
	defer srv.Close()

	c := &Client{
		HTTPClient:  srv.Client(),
		Token:       "test-token",
		RestBaseURL: srv.URL,
	}

	ok, err := c.IsAncestor(context.Background(), "tailscale", "corp", "abc", "def")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Error("expected true for 'behind' status")
	}
}

func TestIsAncestor_Identical(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"status":"identical"}`))
	}))
	defer srv.Close()

	c := &Client{
		HTTPClient:  srv.Client(),
		Token:       "test-token",
		RestBaseURL: srv.URL,
	}

	ok, err := c.IsAncestor(context.Background(), "tailscale", "corp", "abc", "abc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Error("expected true for 'identical' status")
	}
}

// TestIsAncestor_CacheKeyIncludesDeployedSHA guards against the cache returning
// one deployment's answer for another. The same commit can be contained in the
// control deployment but not in the consoled one.
func TestIsAncestor_CacheKeyIncludesDeployedSHA(t *testing.T) {
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		switch r.URL.Path {
		case "/repos/tailscale/corp/compare/control...abc":
			w.Write([]byte(`{"status":"behind"}`))
		case "/repos/tailscale/corp/compare/consoled...abc":
			w.Write([]byte(`{"status":"ahead"}`))
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	c := &Client{
		HTTPClient:  srv.Client(),
		Token:       "test-token",
		RestBaseURL: srv.URL,
	}

	inControl, err := c.IsAncestor(context.Background(), "tailscale", "corp", "abc", "control")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !inControl {
		t.Error("expected commit to be deployed to control")
	}

	inConsoled, err := c.IsAncestor(context.Background(), "tailscale", "corp", "abc", "consoled")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if inConsoled {
		t.Error("expected commit NOT to be deployed to consoled (stale cache hit?)")
	}

	if requests != 2 {
		t.Errorf("expected 2 compare requests, got %d", requests)
	}

	// Repeating either check must be served from cache.
	if _, err := c.IsAncestor(context.Background(), "tailscale", "corp", "abc", "control"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if requests != 2 {
		t.Errorf("expected repeat check to be cached, got %d requests", requests)
	}
}

func TestIsAncestor_NotFoundCached(t *testing.T) {
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	c := &Client{
		HTTPClient:  srv.Client(),
		Token:       "test-token",
		RestBaseURL: srv.URL,
	}

	for i := 0; i < 3; i++ {
		ok, err := c.IsAncestor(context.Background(), "tailscale", "corp", "missing", "def")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ok {
			t.Error("expected false for unknown commit")
		}
	}
	if requests != 1 {
		t.Errorf("expected the 404 result to be cached, got %d requests", requests)
	}
}

func TestIsAncestor_Ahead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"status":"ahead"}`))
	}))
	defer srv.Close()

	c := &Client{
		HTTPClient:  srv.Client(),
		Token:       "test-token",
		RestBaseURL: srv.URL,
	}

	ok, err := c.IsAncestor(context.Background(), "tailscale", "corp", "abc", "def")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ok {
		t.Error("expected false for 'ahead' status")
	}
}

func TestIsAncestor_Diverged(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"status":"diverged"}`))
	}))
	defer srv.Close()

	c := &Client{
		HTTPClient:  srv.Client(),
		Token:       "test-token",
		RestBaseURL: srv.URL,
	}

	ok, err := c.IsAncestor(context.Background(), "tailscale", "corp", "abc", "def")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ok {
		t.Error("expected false for 'diverged' status")
	}
}

func TestIsAncestor_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	c := &Client{
		HTTPClient:  srv.Client(),
		Token:       "test-token",
		RestBaseURL: srv.URL,
	}

	ok, err := c.IsAncestor(context.Background(), "tailscale", "corp", "abc", "def")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ok {
		t.Error("expected false for 404")
	}
}

func TestUpdateItemStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		json.Unmarshal(body, &req)

		if req.Variables["projectId"] != "PVT_1" {
			t.Errorf("got projectId %v", req.Variables["projectId"])
		}
		if req.Variables["itemId"] != "PVTI_1" {
			t.Errorf("got itemId %v", req.Variables["itemId"])
		}

		w.Write([]byte(`{"data":{"updateProjectV2ItemFieldValue":{"projectV2Item":{"id":"PVTI_1"}}}}`))
	}))
	defer srv.Close()

	c := &Client{
		HTTPClient: srv.Client(),
		Token:      "test-token",
		GraphQLURL: srv.URL,
	}

	err := c.UpdateItemStatus(context.Background(), "PVT_1", "PVTI_1", "F1", "O1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestUpdateItemStatus_Error(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"errors":[{"message":"Insufficient permissions"}]}`))
	}))
	defer srv.Close()

	c := &Client{
		HTTPClient: srv.Client(),
		Token:      "test-token",
		GraphQLURL: srv.URL,
	}

	err := c.UpdateItemStatus(context.Background(), "PVT_1", "PVTI_1", "F1", "O1")
	if err == nil {
		t.Fatal("expected error for GraphQL error response")
	}
}

func TestListIssueComments_Pagination(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/tailscale/corp/issues/42/comments" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		switch r.URL.Query().Get("page") {
		case "1":
			comments := make([]IssueComment, commentsPerPage)
			for i := range comments {
				comments[i] = IssueComment{ID: int64(i), Body: "filler"}
			}
			json.NewEncoder(w).Encode(comments)
		case "2":
			json.NewEncoder(w).Encode([]IssueComment{{ID: 999, Body: "last"}})
		default:
			t.Errorf("unexpected page: %s", r.URL.Query().Get("page"))
		}
	}))
	defer srv.Close()

	c := &Client{HTTPClient: srv.Client(), Token: "test-token", RestBaseURL: srv.URL}

	comments, err := c.ListIssueComments(context.Background(), "tailscale", "corp", 42)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(comments) != commentsPerPage+1 {
		t.Fatalf("got %d comments, want %d", len(comments), commentsPerPage+1)
	}
	if comments[len(comments)-1].Body != "last" {
		t.Errorf("last comment = %q", comments[len(comments)-1].Body)
	}
}

func TestListIssueComments_TooMany(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		comments := make([]IssueComment, commentsPerPage)
		json.NewEncoder(w).Encode(comments)
	}))
	defer srv.Close()

	c := &Client{HTTPClient: srv.Client(), Token: "test-token", RestBaseURL: srv.URL}

	_, err := c.ListIssueComments(context.Background(), "tailscale", "corp", 42)
	if !errors.Is(err, ErrTooManyComments) {
		t.Fatalf("expected ErrTooManyComments, got %v", err)
	}
}

func TestCreateIssueComment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if r.URL.Path != "/repos/tailscale/corp/issues/42/comments" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decoding request body: %v", err)
		}
		if body["body"] != "Deployed to consoled" {
			t.Errorf("body = %q", body["body"])
		}
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"id":1,"html_url":"https://github.com/tailscale/corp/issues/42#issuecomment-1"}`))
	}))
	defer srv.Close()

	c := &Client{HTTPClient: srv.Client(), Token: "test-token", RestBaseURL: srv.URL}

	url, err := c.CreateIssueComment(context.Background(), "tailscale", "corp", 42, "Deployed to consoled")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if url != "https://github.com/tailscale/corp/issues/42#issuecomment-1" {
		t.Errorf("html url = %s", url)
	}
}

func TestCreateIssueComment_ForbiddenMentionsPermission(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"message":"Resource not accessible by integration"}`))
	}))
	defer srv.Close()

	c := &Client{HTTPClient: srv.Client(), Token: "test-token", RestBaseURL: srv.URL}

	_, err := c.CreateIssueComment(context.Background(), "tailscale", "corp", 42, "hello")
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "Issues: write") {
		t.Errorf("error should name the missing permission, got: %v", err)
	}
}

func TestCommitExists(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/tailscale/corp/commits/known" {
			w.Write([]byte(`{"sha":"known"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	c := &Client{HTTPClient: srv.Client(), Token: "test-token", RestBaseURL: srv.URL}

	ok, err := c.CommitExists(context.Background(), "tailscale", "corp", "known")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Error("expected known commit to exist")
	}

	ok, err = c.CommitExists(context.Background(), "tailscale", "corp", "missing")
	if err != nil {
		t.Fatalf("unexpected error for missing commit: %v", err)
	}
	if ok {
		t.Error("expected missing commit to not exist")
	}
}
