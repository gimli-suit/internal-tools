package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type fakeGH struct {
	mu sync.Mutex

	status int
	body   string

	gotPath   string
	gotAuth   string
	gotAccept string
	gotIssue  map[string]any
}

func (f *fakeGH) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.gotPath = r.URL.Path
		f.gotAuth = r.Header.Get("Authorization")
		f.gotAccept = r.Header.Get("Accept")
		// Reset first: decoding into a non-nil map merges rather than
		// replaces, so a field absent from this request would otherwise
		// linger from the previous one.
		f.gotIssue = map[string]any{}
		json.NewDecoder(r.Body).Decode(&f.gotIssue)

		w.Header().Set("Content-Type", "application/json")
		if f.status != 0 {
			w.WriteHeader(f.status)
		}
		body := f.body
		if body == "" {
			body = `{"number":4321,"html_url":"https://github.com/tailscale/Billing/issues/4321"}`
		}
		w.Write([]byte(body))
	}
}

func newFake(t *testing.T) (*fakeGH, *Client) {
	t.Helper()
	f := &fakeGH{}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	c := New("tailscale", "Billing", func(context.Context) (string, error) { return "ghs-token", nil }, srv.Client())
	c.BaseURL = srv.URL
	return f, c
}

func (f *fakeGH) seen() (string, string, map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gotPath, f.gotAuth, f.gotIssue
}

func fullRequest() SupportRequest {
	return SupportRequest{
		Title:        "Checkout failing for Acme Corp",
		Severity:     "Sev2 - High",
		Priority:     "P1 - High",
		CustomerName: "Acme Corp",
		TailnetID:    "acme.com",
		Description:  "Card declined on plan upgrade since 14:00 UTC.",
		SlackLink:    "https://tailscale.slack.com/archives/C04KZREG0DA/p1700000000000100",
		Requester:    "brooks",
	}
}

func TestCreateIssuePostsToTheRightRepo(t *testing.T) {
	f, c := newFake(t)

	issue, err := c.CreateSupportRequest(context.Background(), fullRequest(), "")
	if err != nil {
		t.Fatalf("CreateSupportRequest: %v", err)
	}

	path, auth, _ := f.seen()
	if path != "/repos/tailscale/Billing/issues" {
		t.Errorf("path = %q", path)
	}
	if auth != "Bearer ghs-token" {
		t.Errorf("Authorization = %q", auth)
	}
	if issue.Number != 4321 {
		t.Errorf("Number = %d, want 4321", issue.Number)
	}
	if issue.URL == "" {
		t.Error("URL is empty; the Slack reply needs a link")
	}
}

func TestBodyMatchesGitHubIssueFormRendering(t *testing.T) {
	// GitHub renders a submitted issue form as "### <label>" followed by
	// the value. Matching that shape exactly is what makes a bot-filed
	// issue indistinguishable from a human one, and keeps anything parsing
	// the form output working.
	f, c := newFake(t)

	if _, err := c.CreateSupportRequest(context.Background(), fullRequest(), ""); err != nil {
		t.Fatalf("CreateSupportRequest: %v", err)
	}

	_, _, issue := f.seen()
	body, _ := issue["body"].(string)

	for _, want := range []string{
		"### Severity level\n\nSev2 - High",
		"### Priority\n\nP1 - High",
		"### Customer name\n\nAcme Corp",
		"### Tailnet ID\n\nacme.com",
		"### Description of issue\n\nCard declined on plan upgrade since 14:00 UTC.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing section:\n%s\n\n--- actual body ---\n%s", want, body)
		}
	}
}

func TestFieldOrderMatchesTheTemplate(t *testing.T) {
	f, c := newFake(t)
	if _, err := c.CreateSupportRequest(context.Background(), fullRequest(), ""); err != nil {
		t.Fatalf("CreateSupportRequest: %v", err)
	}
	_, _, issue := f.seen()
	body, _ := issue["body"].(string)

	order := []string{"Severity level", "Priority", "Customer name", "Tailnet ID", "Description of issue"}
	last := -1
	for _, h := range order {
		i := strings.Index(body, "### "+h)
		if i < 0 {
			t.Fatalf("body has no %q section", h)
		}
		if i < last {
			t.Errorf("section %q appears out of template order", h)
		}
		last = i
	}
}

func TestSupportLabelIsAppliedExplicitly(t *testing.T) {
	// The template applies "support" automatically only through the web
	// form. Issues created via the API get no labels unless we send them.
	f, c := newFake(t)

	if _, err := c.CreateSupportRequest(context.Background(), fullRequest(), ""); err != nil {
		t.Fatalf("CreateSupportRequest: %v", err)
	}

	_, _, issue := f.seen()
	labels, _ := issue["labels"].([]any)
	var got []string
	for _, l := range labels {
		got = append(got, l.(string))
	}
	if !containsStr(got, "support") {
		t.Errorf("labels = %v, want the template's support label", got)
	}
}

func TestAssigneeIsSetWhenKnownAndOmittedWhenNot(t *testing.T) {
	// Never guessed. An issue assigned to the wrong person is worse than
	// an unassigned one, because it looks handled.
	f, c := newFake(t)

	if _, err := c.CreateSupportRequest(context.Background(), fullRequest(), "brooksio"); err != nil {
		t.Fatalf("with assignee: %v", err)
	}
	_, _, issue := f.seen()
	assignees, _ := issue["assignees"].([]any)
	if len(assignees) != 1 || assignees[0] != "brooksio" {
		t.Errorf("assignees = %v, want [brooksio]", assignees)
	}

	if _, err := c.CreateSupportRequest(context.Background(), fullRequest(), ""); err != nil {
		t.Fatalf("without assignee: %v", err)
	}
	_, _, issue = f.seen()
	if a, present := issue["assignees"]; present {
		if list, _ := a.([]any); len(list) != 0 {
			t.Errorf("assignees = %v, want none when no login is known", a)
		}
	}
}

func TestSlackThreadIsLinkedFromTheIssue(t *testing.T) {
	// A triager's first question is always "what did they actually say?".
	f, c := newFake(t)

	if _, err := c.CreateSupportRequest(context.Background(), fullRequest(), ""); err != nil {
		t.Fatalf("CreateSupportRequest: %v", err)
	}

	_, _, issue := f.seen()
	body, _ := issue["body"].(string)
	if !strings.Contains(body, "tailscale.slack.com/archives/C04KZREG0DA") {
		t.Errorf("body does not link the Slack thread:\n%s", body)
	}
	if !strings.Contains(body, "brooks") {
		t.Errorf("body does not name the requester:\n%s", body)
	}
}

func TestBodyDisclosesThatSeverityWasBotAssigned(t *testing.T) {
	// A triager must be able to tell a judgement the bot made from one a
	// human made, or the bot's guess silently acquires the authority of a
	// decision.
	f, c := newFake(t)

	if _, err := c.CreateSupportRequest(context.Background(), fullRequest(), ""); err != nil {
		t.Fatalf("CreateSupportRequest: %v", err)
	}

	_, _, issue := f.seen()
	body := strings.ToLower(issue["body"].(string))
	if !strings.Contains(body, "bgp-bot") {
		t.Errorf("body does not disclose that a bot filed it:\n%s", body)
	}
	if !strings.Contains(body, "confirm") && !strings.Contains(body, "unconfirmed") {
		t.Errorf("body does not flag severity/priority as needing confirmation:\n%s", body)
	}
}

func TestAPIErrorIsSurfaced(t *testing.T) {
	f, c := newFake(t)
	f.status = http.StatusUnprocessableEntity
	f.body = `{"message":"Validation Failed","errors":[{"field":"assignees","code":"invalid"}]}`

	_, err := c.CreateSupportRequest(context.Background(), fullRequest(), "nosuchuser")

	if err == nil {
		t.Fatal("got nil error from a 422")
	}
	if !strings.Contains(err.Error(), "Validation Failed") {
		t.Errorf("error %q does not carry GitHub's message", err)
	}
}

func TestTokenFailureIsSurfacedWithoutCallingTheAPI(t *testing.T) {
	f := &fakeGH{}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	c := New("tailscale", "Billing", func(context.Context) (string, error) {
		return "", errTest
	}, srv.Client())
	c.BaseURL = srv.URL

	if _, err := c.CreateSupportRequest(context.Background(), fullRequest(), ""); err == nil {
		t.Fatal("got nil error when the token could not be minted")
	}
	if path, _, _ := f.seen(); path != "" {
		t.Errorf("called the API at %q despite having no token", path)
	}
}

var errTest = &testError{"no installation token"}

type testError struct{ s string }

func (e *testError) Error() string { return e.s }

func containsStr(hay []string, needle string) bool {
	for _, h := range hay {
		if h == needle {
			return true
		}
	}
	return false
}
