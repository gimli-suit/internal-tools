// Package agentapi is the HTTP seam between the bot and the agent.
//
// The two run as separate pods because Aperture's customer-data connectors
// are only granted to callers with no internet egress, and the bot needs
// internet egress to reach Slack. So the agent reviews with no credentials
// and no way out to the internet, and hands observations back over this
// interface; the bot decides what is worth saying and says it.
//
// The wire format is deliberately one-shot and stateless: a request names a
// team and a time, a response reports what was seen. No tracker state
// crosses the boundary, because all of it lives on the bot side.
package agentapi

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/bgp-bot/internal/config"
	"github.com/bgp-bot/internal/review"
)

// reviewPath is the one endpoint that does work.
const reviewPath = "/review"

// A Reviewer performs one review. *review.Reviewer satisfies it.
type Reviewer interface {
	Run(ctx context.Context, team config.Team, now time.Time) (review.Observation, error)
}

// request is what the bot sends.
type request struct {
	Team config.Team `json:"team"`
	Now  time.Time   `json:"now"`
}

// response is what the agent returns. Error is set instead of Observation
// when the review failed, so the caller can tell a failure from a clean
// cycle rather than treating one as the other.
type response struct {
	Observation review.Observation `json:"observation"`
	Error       string             `json:"error,omitempty"`
}

// NewServer returns the agent's HTTP handler.
//
// token guards /review. The agent holds no credentials of its own, but it
// can spend money and read customer data on request, so it must not answer
// to anything that can merely reach it.
func NewServer(rv Reviewer, token string) http.Handler {
	mux := http.NewServeMux()

	// Unauthenticated: the kubelet probes it and has no credentials.
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprintln(w, "ok")
	})

	mux.HandleFunc(reviewPath, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "only POST is supported", http.StatusMethodNotAllowed)
			return
		}
		if !authorized(r, token) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		var req request
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
			return
		}

		obs, err := rv.Run(r.Context(), req.Team, req.Now)
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			// 200 with an error field, not an HTTP error status: the
			// distinction the caller needs is "the review failed" versus
			// "the review found nothing", and carrying the agent's own
			// message is what makes that actionable.
			json.NewEncoder(w).Encode(response{Error: err.Error()})
			return
		}
		json.NewEncoder(w).Encode(response{Observation: obs})
	})

	return mux
}

// authorized compares the bearer token in constant time.
func authorized(r *http.Request, want string) bool {
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// A Client calls the agent. It satisfies cycle.Reviewer, so the bot cannot
// tell whether the review ran in-process or in another pod.
type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

// NewClient returns a Client for the agent at baseURL.
func NewClient(baseURL, token string, hc *http.Client) *Client {
	if hc == nil {
		// Generous: a review makes several model calls, and the agent has
		// its own timeout. This is a backstop, not the real bound.
		hc = &http.Client{Timeout: 15 * time.Minute}
	}
	return &Client{baseURL: strings.TrimSuffix(baseURL, "/"), token: token, http: hc}
}

// Run asks the agent to review a team.
func (c *Client) Run(ctx context.Context, team config.Team, now time.Time) (review.Observation, error) {
	body, err := json.Marshal(request{Team: team, Now: now})
	if err != nil {
		return review.Observation{}, fmt.Errorf("agentapi: encoding request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+reviewPath, bytes.NewReader(body))
	if err != nil {
		return review.Observation{}, fmt.Errorf("agentapi: building request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.http.Do(req)
	if err != nil {
		return review.Observation{}, fmt.Errorf("agentapi: calling agent: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<12))
		return review.Observation{}, fmt.Errorf("agentapi: agent returned %s: %s", resp.Status, bytes.TrimSpace(msg))
	}

	var out response
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return review.Observation{}, fmt.Errorf("agentapi: decoding response: %w", err)
	}
	if out.Error != "" {
		return review.Observation{}, fmt.Errorf("agentapi: %s", out.Error)
	}
	return out.Observation, nil
}
