// Package pagerduty reports who currently holds a team's pager.
//
// Read-only, deliberately. bgp-bot is intended to take over the rotation
// sync from pd-rotation-slack-sync eventually, which will mean writing
// Slack user groups; until that migration is planned, this package only
// asks PagerDuty who is on call and nothing else.
//
// Ported from pd-rotation-slack-sync/internal/pagerduty, with the user's
// name carried alongside the email and a schedule gap distinguished from a
// failure.
package pagerduty

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// APIBaseURL is PagerDuty's REST API root.
const APIBaseURL = "https://api.pagerduty.com"

// ErrNoOneOnCall reports that the schedule has nobody at escalation level
// 1 right now.
//
// A real state, not a failure: rotas have gaps. Callers should carry on —
// file the request unassigned and say so — rather than dropping work
// because nobody was holding the pager at that moment.
var ErrNoOneOnCall = errors.New("pagerduty: nobody is on call")

// primaryEscalationLevel is the person actually holding the pager.
// Higher levels are backups who are not expecting to be interrupted.
const primaryEscalationLevel = 1

// An OnCall is whoever currently holds the pager.
type OnCall struct {
	ID    string // PagerDuty user ID
	Name  string
	Email string
}

// A Client queries PagerDuty.
type Client struct {
	HTTPClient *http.Client
	APIToken   string
	BaseURL    string
}

// New returns a Client for the real PagerDuty API.
func New(token string, hc *http.Client) *Client {
	if hc == nil {
		hc = http.DefaultClient
	}
	return &Client{HTTPClient: hc, APIToken: token, BaseURL: APIBaseURL}
}

type oncallsResponse struct {
	Oncalls []struct {
		EscalationLevel int `json:"escalation_level"`
		User            struct {
			ID      string `json:"id"`
			Summary string `json:"summary"`
		} `json:"user"`
	} `json:"oncalls"`
}

type userResponse struct {
	User struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Email string `json:"email"`
	} `json:"user"`
}

// CurrentOnCall returns whoever is at escalation level 1 on the schedule.
func (c *Client) CurrentOnCall(ctx context.Context, scheduleID string) (OnCall, error) {
	now := time.Now().UTC()
	params := url.Values{}
	params.Set("schedule_ids[]", scheduleID)
	params.Set("earliest", "true")
	params.Set("since", now.Format(time.RFC3339))
	params.Set("until", now.Add(time.Minute).Format(time.RFC3339))

	var oncalls oncallsResponse
	if err := c.get(ctx, "/oncalls?"+params.Encode(), &oncalls); err != nil {
		return OnCall{}, err
	}

	var userID, summary string
	for _, entry := range oncalls.Oncalls {
		if entry.EscalationLevel == primaryEscalationLevel {
			userID, summary = entry.User.ID, entry.User.Summary
			break
		}
	}
	if userID == "" {
		return OnCall{}, fmt.Errorf("%w for schedule %s", ErrNoOneOnCall, scheduleID)
	}

	// The oncalls response carries only a summary, so fetch the user for a
	// reliable name and the email.
	var user userResponse
	if err := c.get(ctx, "/users/"+userID, &user); err != nil {
		return OnCall{}, err
	}
	if user.User.Email == "" {
		return OnCall{}, fmt.Errorf("pagerduty: user %s has no email address", userID)
	}

	name := user.User.Name
	if name == "" {
		name = summary
	}
	return OnCall{ID: userID, Name: name, Email: user.User.Email}, nil
}

// get performs one authenticated GET and decodes the result.
func (c *Client) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+path, nil)
	if err != nil {
		return fmt.Errorf("pagerduty: building request for %s: %w", path, err)
	}
	req.Header.Set("Authorization", "Token token="+c.APIToken)
	req.Header.Set("Accept", "application/vnd.pagerduty+json;version=2")

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("pagerduty: calling %s: %w", path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("pagerduty: %s returned %s", path, resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("pagerduty: decoding %s response: %w", path, err)
	}
	return nil
}
