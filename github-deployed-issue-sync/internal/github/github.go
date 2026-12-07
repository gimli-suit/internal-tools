package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
)

// ProjectQuerier fetches project items from a GitHub Project V2.
type ProjectQuerier interface {
	GetProjectItems(ctx context.Context, projectNumber int) (*ProjectData, error)
}

// AncestorChecker checks if a commit is an ancestor of another.
type AncestorChecker interface {
	IsAncestor(ctx context.Context, owner, repo, commitSHA, deployedSHA string) (bool, error)
}

// StatusUpdater updates a project item's status field.
type StatusUpdater interface {
	UpdateItemStatus(ctx context.Context, projectID, itemID, fieldID, optionID string) error
}

// IterationUpdater updates a project item's iteration field.
type IterationUpdater interface {
	UpdateItemIteration(ctx context.Context, projectID, itemID, fieldID, iterationID string) error
}

// IssueCommenter reads and posts issue comments. Reading and writing are one
// interface because they are only ever used as a check-then-post pair: existing
// comments are scanned for a marker before a new comment is added.
type IssueCommenter interface {
	ListIssueComments(ctx context.Context, owner, repo string, issueNumber int) ([]IssueComment, error)
	CreateIssueComment(ctx context.Context, owner, repo string, issueNumber int, body string) (htmlURL string, err error)
}

// CommitChecker reports whether a commit exists in a repository.
type CommitChecker interface {
	CommitExists(ctx context.Context, owner, repo, sha string) (bool, error)
}

// IssueComment is an existing comment on an issue.
type IssueComment struct {
	ID   int64  `json:"id"`
	Body string `json:"body"`
}

// ErrTooManyComments is returned when an issue has more comments than
// ListIssueComments will page through. Callers must treat it as "cannot verify"
// and skip posting rather than risk a duplicate.
var ErrTooManyComments = errors.New("issue has too many comments to scan")

const (
	commentsPerPage = 100
	maxCommentPages = 5
)

// Iteration represents a project iteration (sprint).
type Iteration struct {
	ID        string
	Title     string
	StartDate string // "2026-01-01" format
	Duration  int    // days
}

// ProjectData holds the project metadata and all items.
type ProjectData struct {
	ProjectID        string
	StatusFieldID    string
	ShippedOptionID  string
	StatusOptions    []string
	IterationFieldID string
	Iterations       []Iteration
	Items            []ProjectItem
}

// ProjectItem is a single item in the project board.
type ProjectItem struct {
	ItemID             string
	CurrentStatus      string
	CurrentIterationID string
	Issue              *Issue
}

// Issue is a GitHub issue with its closing PRs.
type Issue struct {
	Number     int
	Title      string
	Closed     bool
	ClosedAt   string // ISO 8601 timestamp, e.g. "2026-04-15T10:30:00Z"
	Repository string // "owner/repo"
	ClosingPRs []PullRequest
}

// PullRequest is a PR linked to an issue.
type PullRequest struct {
	Number      int
	Merged      bool
	MergeCommit string
	Repository  string // "owner/repo"
}

// Client implements ProjectQuerier, AncestorChecker, StatusUpdater, and IterationUpdater.
type Client struct {
	HTTPClient  *http.Client
	Token       string
	GraphQLURL  string
	RestBaseURL string
	Org         string

	// cache for IsAncestor results, keyed by "owner/repo:deployedSHA...commitSHA".
	// The deployed SHA must be part of the key: the same commit can be contained
	// in one deployment (control) and not another (consoled).
	ancestorCache map[string]bool
}

func (c *Client) logWarning(msg string) {
	slog.Warn(msg)
}

// graphqlRequest sends a GraphQL query and decodes the response.
// If the response contains both data and errors (partial success),
// the data is decoded and errors are returned separately as warnings.
func (c *Client) graphqlRequest(ctx context.Context, query string, variables map[string]any, result any) error {
	body := map[string]any{
		"query":     query,
		"variables": variables,
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshaling graphql request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.GraphQLURL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("creating graphql request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("executing graphql request: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("reading graphql response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("graphql returned status %d: %s", resp.StatusCode, respBody)
	}

	var gqlResp struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(respBody, &gqlResp); err != nil {
		return fmt.Errorf("decoding graphql response: %w", err)
	}

	hasData := len(gqlResp.Data) > 0 && string(gqlResp.Data) != "null"

	// If there are errors but no data, fail hard.
	if len(gqlResp.Errors) > 0 && !hasData {
		return fmt.Errorf("graphql error: %s", gqlResp.Errors[0].Message)
	}

	// If there is data, decode it. Errors alongside data are partial
	// failures (e.g. inaccessible issues in a project) — log and continue.
	if result != nil && hasData {
		if err := json.Unmarshal(gqlResp.Data, result); err != nil {
			return fmt.Errorf("decoding graphql data: %w", err)
		}
	}

	if len(gqlResp.Errors) > 0 {
		for _, e := range gqlResp.Errors {
			c.logWarning("graphql partial error (some items may be inaccessible): " + e.Message)
		}
	}

	return nil
}

// GraphQL query for fetching project items with their linked PRs.
const projectItemsQuery = `
query($org: String!, $number: Int!, $cursor: String) {
  organization(login: $org) {
    projectV2(number: $number) {
      id
      statusField: field(name: "Status") {
        ... on ProjectV2SingleSelectField {
          id
          options {
            id
            name
          }
        }
      }
      iterationField: field(name: "Iteration") {
        ... on ProjectV2IterationField {
          id
          configuration {
            iterations {
              id
              title
              startDate
              duration
            }
            completedIterations {
              id
              title
              startDate
              duration
            }
          }
        }
      }
      items(first: 100, after: $cursor) {
        totalCount
        pageInfo {
          hasNextPage
          endCursor
        }
        nodes {
          id
          statusValue: fieldValueByName(name: "Status") {
            ... on ProjectV2ItemFieldSingleSelectValue {
              name
            }
          }
          iterationValue: fieldValueByName(name: "Iteration") {
            ... on ProjectV2ItemFieldIterationValue {
              iterationId
            }
          }
          content {
            ... on Issue {
              number
              title
              state
              closedAt
              repository {
                nameWithOwner
              }
              timelineItems(itemTypes: [CROSS_REFERENCED_EVENT, CONNECTED_EVENT], first: 50) {
                nodes {
                  __typename
                  ... on CrossReferencedEvent {
                    willCloseTarget
                    source {
                      ... on PullRequest {
                        number
                        merged
                        mergeCommit {
                          oid
                        }
                        repository {
                          nameWithOwner
                        }
                      }
                    }
                  }
                  ... on ConnectedEvent {
                    subject {
                      ... on PullRequest {
                        number
                        merged
                        mergeCommit {
                          oid
                        }
                        repository {
                          nameWithOwner
                        }
                      }
                    }
                  }
                }
              }
            }
          }
        }
      }
    }
  }
}
`

// Response types for the project items query.
type projectQueryResponse struct {
	Organization struct {
		ProjectV2 struct {
			ID          string `json:"id"`
			StatusField struct {
				ID      string `json:"id"`
				Options []struct {
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"options"`
			} `json:"statusField"`
			IterationField struct {
				ID            string `json:"id"`
				Configuration struct {
					Iterations []struct {
						ID        string `json:"id"`
						Title     string `json:"title"`
						StartDate string `json:"startDate"`
						Duration  int    `json:"duration"`
					} `json:"iterations"`
					CompletedIterations []struct {
						ID        string `json:"id"`
						Title     string `json:"title"`
						StartDate string `json:"startDate"`
						Duration  int    `json:"duration"`
					} `json:"completedIterations"`
				} `json:"configuration"`
			} `json:"iterationField"`
			Items struct {
				TotalCount int `json:"totalCount"`
				PageInfo   struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
				Nodes []projectItemNode `json:"nodes"`
			} `json:"items"`
		} `json:"projectV2"`
	} `json:"organization"`
}

type projectItemNode struct {
	ID          string `json:"id"`
	StatusValue struct {
		Name string `json:"name"`
	} `json:"statusValue"`
	IterationValue struct {
		IterationID string `json:"iterationId"`
	} `json:"iterationValue"`
	Content struct {
		Number   int    `json:"number"`
		Title    string `json:"title"`
		State    string `json:"state"`
		ClosedAt string `json:"closedAt"`
		Repository *struct {
			NameWithOwner string `json:"nameWithOwner"`
		} `json:"repository"`
		TimelineItems *struct {
			Nodes []timelineEventNode `json:"nodes"`
		} `json:"timelineItems"`
	} `json:"content"`
}

type timelineEventNode struct {
	Typename string `json:"__typename"`
	// CrossReferencedEvent fields
	WillCloseTarget bool `json:"willCloseTarget"`
	Source          struct {
		Number      int  `json:"number"`
		Merged      bool `json:"merged"`
		MergeCommit *struct {
			OID string `json:"oid"`
		} `json:"mergeCommit"`
		Repository *struct {
			NameWithOwner string `json:"nameWithOwner"`
		} `json:"repository"`
	} `json:"source"`
	// ConnectedEvent fields
	Subject struct {
		Number      int  `json:"number"`
		Merged      bool `json:"merged"`
		MergeCommit *struct {
			OID string `json:"oid"`
		} `json:"mergeCommit"`
		Repository *struct {
			NameWithOwner string `json:"nameWithOwner"`
		} `json:"repository"`
	} `json:"subject"`
}

// GetProjectItems fetches all items from the given project.
func (c *Client) GetProjectItems(ctx context.Context, projectNumber int) (*ProjectData, error) {
	pd := &ProjectData{}
	var cursor *string

	for {
		vars := map[string]any{
			"org":    c.Org,
			"number": projectNumber,
		}
		if cursor != nil {
			vars["cursor"] = *cursor
		}

		var resp projectQueryResponse
		if err := c.graphqlRequest(ctx, projectItemsQuery, vars, &resp); err != nil {
			return nil, fmt.Errorf("querying project items: %w", err)
		}

		proj := resp.Organization.ProjectV2

			if pd.ProjectID == "" {
				slog.Info("project total items", "total", proj.Items.TotalCount)
			}

		// Set project metadata on first page.
		if pd.ProjectID == "" {
			pd.ProjectID = proj.ID
			pd.StatusFieldID = proj.StatusField.ID
			for _, opt := range proj.StatusField.Options {
				pd.StatusOptions = append(pd.StatusOptions, opt.Name)
				normalized := strings.Join(strings.Fields(opt.Name), " ")
				if normalized == "🚢 Shipped" {
					pd.ShippedOptionID = opt.ID
				}
			}
			pd.IterationFieldID = proj.IterationField.ID
			for _, it := range proj.IterationField.Configuration.Iterations {
				pd.Iterations = append(pd.Iterations, Iteration{ID: it.ID, Title: it.Title, StartDate: it.StartDate, Duration: it.Duration})
			}
			for _, it := range proj.IterationField.Configuration.CompletedIterations {
				pd.Iterations = append(pd.Iterations, Iteration{ID: it.ID, Title: it.Title, StartDate: it.StartDate, Duration: it.Duration})
			}
		}

		for _, node := range proj.Items.Nodes {
			item := ProjectItem{
				ItemID:             node.ID,
				CurrentStatus:      node.StatusValue.Name,
				CurrentIterationID: node.IterationValue.IterationID,
			}

			// Only process Issue content (skip DraftIssues, PRs added directly).
			if node.Content.Repository != nil && node.Content.Number > 0 {
				issue := &Issue{
					Number:     node.Content.Number,
					Title:      node.Content.Title,
					Closed:     node.Content.State == "CLOSED",
					ClosedAt:   node.Content.ClosedAt,
					Repository: node.Content.Repository.NameWithOwner,
				}
				if timeline := node.Content.TimelineItems; timeline != nil {
					seen := make(map[int]bool)
					for _, event := range timeline.Nodes {
						var prNum int
						var prMerged bool
						var prCommit *struct{ OID string `json:"oid"` }
						var prRepo *struct{ NameWithOwner string `json:"nameWithOwner"` }

						switch event.Typename {
						case "CrossReferencedEvent":
							// Include merged cross-referenced PRs even without
							// willCloseTarget, since many teams link PRs to issues
							// without using "Fixes/Closes" keywords.
							if !event.Source.Merged {
								continue
							}
							prNum = event.Source.Number
							prMerged = event.Source.Merged
							prCommit = event.Source.MergeCommit
							prRepo = event.Source.Repository
						case "ConnectedEvent":
							prNum = event.Subject.Number
							prMerged = event.Subject.Merged
							prCommit = event.Subject.MergeCommit
							prRepo = event.Subject.Repository
						default:
							continue
						}

						if prRepo == nil || prNum == 0 {
							continue
						}
						if seen[prNum] {
							continue
						}
						seen[prNum] = true

						p := PullRequest{
							Number:     prNum,
							Merged:     prMerged,
							Repository: prRepo.NameWithOwner,
						}
						if prCommit != nil {
							p.MergeCommit = prCommit.OID
						}
						issue.ClosingPRs = append(issue.ClosingPRs, p)
					}
				}
				item.Issue = issue
			}

			pd.Items = append(pd.Items, item)
		}

		if !proj.Items.PageInfo.HasNextPage {
			break
		}
		cursor = &proj.Items.PageInfo.EndCursor
	}

	return pd, nil
}

// IsAncestor checks if commitSHA is included in the history up to deployedSHA
// using the GitHub compare API. The comparison is done as deployedSHA...commitSHA
// which works correctly with squash-merged PRs. Results are cached per
// repo + deployed SHA + commit.
func (c *Client) IsAncestor(ctx context.Context, owner, repo, commitSHA, deployedSHA string) (bool, error) {
	if c.ancestorCache == nil {
		c.ancestorCache = make(map[string]bool)
	}
	cacheKey := owner + "/" + repo + ":" + deployedSHA + "..." + commitSHA
	if result, ok := c.ancestorCache[cacheKey]; ok {
		return result, nil
	}

	// per_page=1 trims the commit list from the response; only status is used.
	url := fmt.Sprintf("%s/repos/%s/%s/compare/%s...%s?per_page=1", c.RestBaseURL, owner, repo, deployedSHA, commitSHA)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, fmt.Errorf("creating compare request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("executing compare request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		// Unknown commit: cache so the same missing SHA isn't re-requested for
		// every issue that references it.
		c.ancestorCache[cacheKey] = false
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return false, fmt.Errorf("compare API returned status %d: %s", resp.StatusCode, body)
	}

	var result struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return false, fmt.Errorf("decoding compare response: %w", err)
	}

	// With deployedSHA...commitSHA:
	// "behind" = commitSHA is behind deployedSHA (deployed)
	// "identical" = same commit
	isAnc := result.Status == "behind" || result.Status == "identical"
	c.ancestorCache[cacheKey] = isAnc
	return isAnc, nil
}

// restRequest sends a REST request and, when result is non-nil and the response
// is 2xx, decodes the body into it. The status code is always returned so
// callers can branch on it.
func (c *Client) restRequest(ctx context.Context, method, path string, body, result any) (int, error) {
	var reqBody io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, fmt.Errorf("marshaling request body: %w", err)
		}
		reqBody = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.RestBaseURL+path, reqBody)
	if err != nil {
		return 0, fmt.Errorf("creating %s %s request: %w", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("executing %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		respBody, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, fmt.Errorf("%s %s returned status %d: %s", method, path, resp.StatusCode, respBody)
	}

	if result != nil {
		if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
			return resp.StatusCode, fmt.Errorf("decoding %s %s response: %w", method, path, err)
		}
	}
	return resp.StatusCode, nil
}

// CommitExists reports whether sha resolves to a commit in owner/repo.
// It is used as a startup sanity check on a deployed SHA: a SHA from the wrong
// repository makes every compare return 404, which IsAncestor reports as
// "not deployed" and would otherwise fail silently forever.
func (c *Client) CommitExists(ctx context.Context, owner, repo, sha string) (bool, error) {
	path := fmt.Sprintf("/repos/%s/%s/commits/%s", owner, repo, sha)
	status, err := c.restRequest(ctx, http.MethodGet, path, nil, nil)
	if status == http.StatusNotFound || status == http.StatusUnprocessableEntity {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// ListIssueComments returns the comments on an issue, paging up to
// maxCommentPages. If the issue has more comments than that, the comments read
// so far are returned along with ErrTooManyComments.
func (c *Client) ListIssueComments(ctx context.Context, owner, repo string, issueNumber int) ([]IssueComment, error) {
	var all []IssueComment
	for page := 1; page <= maxCommentPages; page++ {
		path := fmt.Sprintf("/repos/%s/%s/issues/%d/comments?per_page=%d&page=%d",
			owner, repo, issueNumber, commentsPerPage, page)

		var batch []IssueComment
		if _, err := c.restRequest(ctx, http.MethodGet, path, nil, &batch); err != nil {
			return all, fmt.Errorf("listing comments on %s/%s#%d: %w", owner, repo, issueNumber, err)
		}
		all = append(all, batch...)

		if len(batch) < commentsPerPage {
			return all, nil
		}
	}
	return all, fmt.Errorf("%s/%s#%d: %w (read %d)", owner, repo, issueNumber, ErrTooManyComments, len(all))
}

// CreateIssueComment posts a comment and returns its HTML URL.
func (c *Client) CreateIssueComment(ctx context.Context, owner, repo string, issueNumber int, body string) (string, error) {
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/comments", owner, repo, issueNumber)

	var created struct {
		HTMLURL string `json:"html_url"`
	}
	status, err := c.restRequest(ctx, http.MethodPost, path, map[string]string{"body": body}, &created)
	if err != nil {
		if status == http.StatusForbidden || status == http.StatusNotFound {
			return "", fmt.Errorf("creating comment on %s/%s#%d: %w (check that the GitHub App has Issues: write and is installed on %s/%s)",
				owner, repo, issueNumber, err, owner, repo)
		}
		return "", fmt.Errorf("creating comment on %s/%s#%d: %w", owner, repo, issueNumber, err)
	}
	return created.HTMLURL, nil
}

// GraphQL mutation for updating a project item's field value.
const updateStatusMutation = `
mutation($projectId: ID!, $itemId: ID!, $fieldId: ID!, $optionId: String!) {
  updateProjectV2ItemFieldValue(
    input: {
      projectId: $projectId
      itemId: $itemId
      fieldId: $fieldId
      value: { singleSelectOptionId: $optionId }
    }
  ) {
    projectV2Item {
      id
    }
  }
}
`

// UpdateItemStatus sets a project item's Status field to the given option.
func (c *Client) UpdateItemStatus(ctx context.Context, projectID, itemID, fieldID, optionID string) error {
	vars := map[string]any{
		"projectId": projectID,
		"itemId":    itemID,
		"fieldId":   fieldID,
		"optionId":  optionID,
	}
	return c.graphqlRequest(ctx, updateStatusMutation, vars, nil)
}

// GraphQL mutation for updating a project item's iteration field.
const updateIterationMutation = `
mutation($projectId: ID!, $itemId: ID!, $fieldId: ID!, $iterationId: String!) {
  updateProjectV2ItemFieldValue(
    input: {
      projectId: $projectId
      itemId: $itemId
      fieldId: $fieldId
      value: { iterationId: $iterationId }
    }
  ) {
    projectV2Item {
      id
    }
  }
}
`

// UpdateItemIteration sets a project item's Iteration field.
func (c *Client) UpdateItemIteration(ctx context.Context, projectID, itemID, fieldID, iterationID string) error {
	vars := map[string]any{
		"projectId":   projectID,
		"itemId":      itemID,
		"fieldId":     fieldID,
		"iterationId": iterationID,
	}
	return c.graphqlRequest(ctx, updateIterationMutation, vars, nil)
}
