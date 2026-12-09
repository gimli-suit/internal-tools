// Package github files support requests as issues on a team's repository.
//
// A note on issue forms: GitHub's issue *templates* are a web-UI feature.
// The REST API takes a plain markdown body, not structured field values,
// so a bot cannot "submit the form". What it can do is render a body in
// exactly the shape GitHub produces when a human submits one — "### Label"
// followed by the value — which keeps bot-filed issues indistinguishable
// from human ones and parseable by anything reading the form output.
//
// The same applies to labels: the template's `labels:` block is applied by
// the web form, so an API-created issue gets none unless they are sent.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// APIBaseURL is GitHub's REST API root.
const APIBaseURL = "https://api.github.com"

// supportLabel is what .github/ISSUE_TEMPLATE/support-request.yml applies
// on the web path, reproduced here for the API path.
const supportLabel = "support"

// A TokenFunc mints an installation token. Keeping auth behind a function
// lets the GitHub App machinery live elsewhere — see
// github-deployed-issue-sync/internal/ghauth — and keeps this testable.
type TokenFunc func(ctx context.Context) (string, error)

// A SupportRequest is one filled-in support-request template.
//
// Field names track the template's field IDs so a change there is easy to
// mirror here.
type SupportRequest struct {
	Title        string // issue title, not a template field
	Severity     string // template dropdown: "Sev1 - Critical" ... "Sev4 - Low"
	Priority     string // template dropdown: "P0 - Blocker" ... "P3 - Low"
	CustomerName string
	TailnetID    string
	Description  string

	// Context appended after the form fields. Not part of the template,
	// but a triager's first question is always what was actually said.
	SlackLink string
	Requester string
}

// An Issue is what GitHub created.
type Issue struct {
	Number int    `json:"number"`
	URL    string `json:"html_url"`
}

// A Client files issues on one repository.
type Client struct {
	Owner      string
	Repo       string
	BaseURL    string
	HTTPClient *http.Client
	Token      TokenFunc
}

// New returns a Client for owner/repo.
func New(owner, repo string, token TokenFunc, hc *http.Client) *Client {
	if hc == nil {
		hc = http.DefaultClient
	}
	return &Client{Owner: owner, Repo: repo, BaseURL: APIBaseURL, HTTPClient: hc, Token: token}
}

// CreateSupportRequest files req. assignee is a GitHub login, or empty.
//
// An empty assignee is left off the request entirely rather than sent as a
// blank: the bot never guesses a login, because an issue assigned to the
// wrong person is worse than an unassigned one — it looks handled.
func (c *Client) CreateSupportRequest(ctx context.Context, req SupportRequest, assignee string) (Issue, error) {
	token, err := c.Token(ctx)
	if err != nil {
		return Issue{}, fmt.Errorf("github: minting installation token: %w", err)
	}

	payload := map[string]any{
		"title":  req.Title,
		"body":   renderBody(req),
		"labels": []string{supportLabel},
	}
	if assignee != "" {
		payload["assignees"] = []string{assignee}
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return Issue{}, fmt.Errorf("github: encoding issue: %w", err)
	}

	url := fmt.Sprintf("%s/repos/%s/%s/issues", c.BaseURL, c.Owner, c.Repo)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return Issue{}, fmt.Errorf("github: building request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Accept", "application/vnd.github+json")
	httpReq.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.HTTPClient.Do(httpReq)
	if err != nil {
		return Issue{}, fmt.Errorf("github: creating issue: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<12))
		return Issue{}, fmt.Errorf("github: creating issue returned %s: %s", resp.Status, bytes.TrimSpace(msg))
	}

	var issue Issue
	if err := json.NewDecoder(resp.Body).Decode(&issue); err != nil {
		return Issue{}, fmt.Errorf("github: decoding issue response: %w", err)
	}
	return issue, nil
}

// formField is one rendered section, in template order.
type formField struct {
	label string
	value string
}

// renderBody produces the markdown GitHub would have produced had a human
// submitted the form, followed by provenance.
func renderBody(req SupportRequest) string {
	fields := []formField{
		{"Severity level", req.Severity},
		{"Priority", req.Priority},
		{"Customer name", req.CustomerName},
		{"Tailnet ID", req.TailnetID},
		{"Description of issue", req.Description},
	}

	var b strings.Builder
	for _, f := range fields {
		value := strings.TrimSpace(f.value)
		if value == "" {
			// GitHub writes this for an empty optional field; matching it
			// keeps the rendering honest rather than inventing content.
			value = "_No response_"
		}
		fmt.Fprintf(&b, "### %s\n\n%s\n\n", f.label, value)
	}

	// Provenance, after the form fields so the issue still reads like a
	// form submission. Severity and priority are the bot's judgement, and
	// a triager must be able to tell that from a human's decision.
	b.WriteString("---\n\n")
	b.WriteString("_Filed automatically by `bgp-bot` from a request in Slack._\n")
	if req.Requester != "" {
		fmt.Fprintf(&b, "Requested by **%s**.\n", req.Requester)
	}
	if req.SlackLink != "" {
		fmt.Fprintf(&b, "Original thread: %s\n", req.SlackLink)
	}
	b.WriteString("\nSeverity and priority were assigned by the bot and are **unconfirmed** — " +
		"please confirm or correct them during triage.\n")

	return b.String()
}
