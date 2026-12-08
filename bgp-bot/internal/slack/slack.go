// Package slack posts the bot's messages.
//
// It follows the same shape as pd-rotation-slack-sync/internal/slack: a
// Client carrying an HTTP client, a bot token, and a base URL, with Slack's
// ok/error envelope mapped onto Go errors. The differences are threading
// support, bounded retry on rate limits, and actionable messages for the two
// failures an operator is most likely to hit on first run.
package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// APIBaseURL is Slack's Web API root.
const APIBaseURL = "https://slack.com/api"

// maxRateLimitRetries bounds retrying a 429. Slack allows roughly one
// chat.postMessage per second per channel, so a burst of findings will be
// throttled; retrying forever would instead stall a review cycle.
const maxRateLimitRetries = 3

// defaultRetryAfter is used when Slack rate-limits without a usable
// Retry-After header.
const defaultRetryAfter = time.Second

// A Message is one post.
type Message struct {
	Channel string
	Text    string
	// ThreadTS, when set, makes this a reply to that message. It is omitted
	// from the request entirely when empty: Slack rejects an empty
	// thread_ts rather than treating it as "post to the channel".
	ThreadTS string
}

// A Client posts to Slack.
type Client struct {
	HTTPClient *http.Client
	APIToken   string
	BaseURL    string

	// sleep is time.Sleep in production and a no-op in tests.
	sleep func(time.Duration)
}

// New returns a Client for the real Slack API.
func New(token string, hc *http.Client) *Client {
	if hc == nil {
		hc = http.DefaultClient
	}
	return &Client{HTTPClient: hc, APIToken: token, BaseURL: APIBaseURL}
}

type response struct {
	OK     bool   `json:"ok"`
	Error  string `json:"error,omitempty"`
	Needed string `json:"needed,omitempty"`
	TS     string `json:"ts,omitempty"`

	// auth.test fields.
	User   string `json:"user,omitempty"`
	UserID string `json:"user_id,omitempty"`
	BotID  string `json:"bot_id,omitempty"`
	Team   string `json:"team,omitempty"`
}

// An Identity is which bot a token actually belongs to.
type Identity struct {
	User   string // handle, e.g. "bgpbot" — Slack may normalise the configured name
	UserID string
	BotID  string
	Team   string
}

// AuthTest reports the identity behind the token.
//
// Worth calling before anything else: a token from a different app in the
// same workspace authenticates perfectly and posts under that app's name,
// so without this check the mistake only shows up as confusing messages
// from the wrong bot.
func (c *Client) AuthTest(ctx context.Context) (Identity, error) {
	res, err := c.call(ctx, "auth.test", map[string]any{})
	if err != nil {
		return Identity{}, err
	}
	if !res.OK {
		return Identity{}, fmt.Errorf("slack: auth.test failed: %s", res.Error)
	}
	return Identity{User: res.User, UserID: res.UserID, BotID: res.BotID, Team: res.Team}, nil
}

// PostMessage posts msg and returns its timestamp, which identifies the
// message for later threading.
func (c *Client) PostMessage(ctx context.Context, msg Message) (string, error) {
	body := map[string]any{"channel": msg.Channel, "text": msg.Text}
	if msg.ThreadTS != "" {
		body["thread_ts"] = msg.ThreadTS
	}

	res, err := c.call(ctx, "chat.postMessage", body)
	if err != nil {
		return "", err
	}
	if !res.OK {
		return "", slackError(res, msg.Channel)
	}
	return res.TS, nil
}

// call posts to one Slack method, retrying a bounded number of times while
// Slack reports rate limiting.
func (c *Client) call(ctx context.Context, method string, body map[string]any) (*response, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encoding %s request: %w", method, err)
	}

	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/"+method, bytes.NewReader(payload))
		if err != nil {
			return nil, fmt.Errorf("creating %s request: %w", method, err)
		}
		req.Header.Set("Authorization", "Bearer "+c.APIToken)
		req.Header.Set("Content-Type", "application/json; charset=utf-8")

		resp, err := c.HTTPClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("calling %s: %w", method, err)
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			wait := retryAfter(resp.Header.Get("Retry-After"))
			resp.Body.Close()
			if attempt >= maxRateLimitRetries {
				return nil, fmt.Errorf("%s: still rate limited after %d retries", method, maxRateLimitRetries)
			}
			c.wait(wait)
			continue
		}

		var res response
		decodeErr := json.NewDecoder(resp.Body).Decode(&res)
		resp.Body.Close()
		if decodeErr != nil {
			return nil, fmt.Errorf("decoding %s response: %w", method, decodeErr)
		}
		return &res, nil
	}
}

func (c *Client) wait(d time.Duration) {
	if c.sleep != nil {
		c.sleep(d)
		return
	}
	time.Sleep(d)
}

func retryAfter(header string) time.Duration {
	if secs, err := strconv.Atoi(header); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return defaultRetryAfter
}

// slackError turns Slack's error code into something an operator can act on.
// The raw codes are terse and the two below account for most first-run
// failures, so spelling out the fix saves a round of confused debugging.
func slackError(res *response, channel string) error {
	switch res.Error {
	case "not_in_channel":
		// The handle is deliberately not named here: Slack normalises it
		// (bgp-bot became bgpbot), so a hardcoded guess sends the operator
		// chasing a user that does not exist. Callers that know the real
		// identity from AuthTest should print it alongside.
		return fmt.Errorf("slack: the bot is not a member of %s; run \"/invite\" for this bot in that channel", channel)
	case "missing_scope":
		needed := res.Needed
		if needed == "" {
			needed = "the required scope"
		}
		return fmt.Errorf("slack: token is missing %s; add it under OAuth & Permissions, then reinstall the app so the token picks it up", needed)
	default:
		return fmt.Errorf("slack: chat.postMessage failed: %s", res.Error)
	}
}
