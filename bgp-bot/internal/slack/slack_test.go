package slack

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeSlack struct {
	mu sync.Mutex

	replies  []string // queued response bodies
	statuses []int    // parallel queue of status codes; 0 means 200
	reqs     []map[string]any
	auths    []string
	paths    []string
}

func (f *fakeSlack) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()

		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.reqs = append(f.reqs, body)
		f.auths = append(f.auths, r.Header.Get("Authorization"))
		f.paths = append(f.paths, r.URL.Path)

		status := http.StatusOK
		if len(f.statuses) > 0 {
			if f.statuses[0] != 0 {
				status = f.statuses[0]
			}
			f.statuses = f.statuses[1:]
		}
		reply := `{"ok":true,"ts":"1700000000.000100"}`
		if len(f.replies) > 0 {
			reply = f.replies[0]
			f.replies = f.replies[1:]
		}

		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "1")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write([]byte(reply))
	}
}

func newFakeSlack(t *testing.T) (*fakeSlack, *Client) {
	t.Helper()
	f := &fakeSlack{}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	c := &Client{HTTPClient: srv.Client(), APIToken: "xoxb-test", BaseURL: srv.URL}
	c.sleep = func(time.Duration) {} // no real waiting in tests
	return f, c
}

func (f *fakeSlack) snapshot() ([]map[string]any, []string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reqs, f.auths, f.paths
}

func TestPostMessageSendsChannelTextAndToken(t *testing.T) {
	f, c := newFakeSlack(t)

	ts, err := c.PostMessage(context.Background(), Message{Channel: "C0CQQ6YCP2Q", Text: "hello"})
	if err != nil {
		t.Fatalf("PostMessage: %v", err)
	}

	reqs, auths, paths := f.snapshot()
	if len(reqs) != 1 {
		t.Fatalf("made %d requests, want 1", len(reqs))
	}
	if reqs[0]["channel"] != "C0CQQ6YCP2Q" || reqs[0]["text"] != "hello" {
		t.Errorf("body = %v, want the channel and text", reqs[0])
	}
	if auths[0] != "Bearer xoxb-test" {
		t.Errorf("Authorization = %q, want Bearer xoxb-test", auths[0])
	}
	if !strings.HasSuffix(paths[0], "/chat.postMessage") {
		t.Errorf("path = %q, want chat.postMessage", paths[0])
	}
	if ts != "1700000000.000100" {
		t.Errorf("ts = %q, want the message timestamp back for threading", ts)
	}
}

func TestPostMessageThreadsWhenGivenAParent(t *testing.T) {
	f, c := newFakeSlack(t)

	_, err := c.PostMessage(context.Background(), Message{
		Channel: "C1", Text: "runbook steps", ThreadTS: "1699999999.000100",
	})
	if err != nil {
		t.Fatalf("PostMessage: %v", err)
	}

	reqs, _, _ := f.snapshot()
	if reqs[0]["thread_ts"] != "1699999999.000100" {
		t.Errorf("thread_ts = %v, want the parent timestamp", reqs[0]["thread_ts"])
	}
}

func TestPostMessageOmitsThreadTSWhenNotThreading(t *testing.T) {
	// Sending an empty thread_ts makes Slack reject the call rather than
	// posting to the channel.
	f, c := newFakeSlack(t)

	if _, err := c.PostMessage(context.Background(), Message{Channel: "C1", Text: "hi"}); err != nil {
		t.Fatalf("PostMessage: %v", err)
	}

	reqs, _, _ := f.snapshot()
	if _, present := reqs[0]["thread_ts"]; present {
		t.Errorf("thread_ts was sent as %v on a non-threaded message", reqs[0]["thread_ts"])
	}
}

func TestNotInChannelErrorExplainsTheFix(t *testing.T) {
	// The likeliest first-run failure: the app is installed but nobody
	// invited the bot. Slack's raw "not_in_channel" does not say what to do.
	f, c := newFakeSlack(t)
	f.replies = []string{`{"ok":false,"error":"not_in_channel"}`}

	_, err := c.PostMessage(context.Background(), Message{Channel: "C0CQQ6YCP2Q", Text: "hi"})

	if err == nil {
		t.Fatal("got nil error for not_in_channel")
	}
	if !strings.Contains(err.Error(), "C0CQQ6YCP2Q") {
		t.Errorf("error %q does not name the channel", err)
	}
	if !strings.Contains(err.Error(), "/invite") {
		t.Errorf("error %q does not tell the operator to invite the bot", err)
	}
}

func TestMissingScopeErrorExplainsTheFix(t *testing.T) {
	// The second-likeliest: scopes changed after install, so the token is stale.
	f, c := newFakeSlack(t)
	f.replies = []string{`{"ok":false,"error":"missing_scope","needed":"chat:write"}`}

	_, err := c.PostMessage(context.Background(), Message{Channel: "C1", Text: "hi"})

	if err == nil {
		t.Fatal("got nil error for missing_scope")
	}
	if !strings.Contains(err.Error(), "reinstall") {
		t.Errorf("error %q does not mention reinstalling the app", err)
	}
}

func TestUnknownSlackErrorIsSurfacedVerbatim(t *testing.T) {
	f, c := newFakeSlack(t)
	f.replies = []string{`{"ok":false,"error":"channel_not_found"}`}

	_, err := c.PostMessage(context.Background(), Message{Channel: "C1", Text: "hi"})

	if err == nil || !strings.Contains(err.Error(), "channel_not_found") {
		t.Errorf("error = %v, want it to carry channel_not_found", err)
	}
}

func TestRateLimitIsRetried(t *testing.T) {
	// Slack rate-limits chat.postMessage to roughly one per second per
	// channel. A review posting several findings at once will hit it.
	f, c := newFakeSlack(t)
	f.statuses = []int{http.StatusTooManyRequests, http.StatusOK}
	f.replies = []string{`{"ok":false,"error":"ratelimited"}`, `{"ok":true,"ts":"1.2"}`}

	ts, err := c.PostMessage(context.Background(), Message{Channel: "C1", Text: "hi"})
	if err != nil {
		t.Fatalf("PostMessage should have retried past the rate limit, got: %v", err)
	}

	reqs, _, _ := f.snapshot()
	if len(reqs) != 2 {
		t.Errorf("made %d requests, want 2 (one retry)", len(reqs))
	}
	if ts != "1.2" {
		t.Errorf("ts = %q, want the retry's timestamp", ts)
	}
}

func TestRateLimitRetriesAreBounded(t *testing.T) {
	f, c := newFakeSlack(t)
	for i := 0; i < 20; i++ {
		f.statuses = append(f.statuses, http.StatusTooManyRequests)
		f.replies = append(f.replies, `{"ok":false,"error":"ratelimited"}`)
	}

	_, err := c.PostMessage(context.Background(), Message{Channel: "C1", Text: "hi"})

	if err == nil {
		t.Fatal("got nil error from a server that always rate-limits")
	}
	reqs, _, _ := f.snapshot()
	if len(reqs) > maxRateLimitRetries+1 {
		t.Errorf("made %d requests, want at most %d", len(reqs), maxRateLimitRetries+1)
	}
}

func TestAuthTestReportsTheBotIdentity(t *testing.T) {
	// Knowing which bot a token belongs to is what catches the mistake of
	// pasting a token from a different app in the same workspace: it
	// authenticates perfectly and posts under the wrong name.
	f, c := newFakeSlack(t)
	f.replies = []string{`{"ok":true,"user":"bgpbot","user_id":"U1","bot_id":"B1","team":"Tailscale"}`}

	id, err := c.AuthTest(context.Background())
	if err != nil {
		t.Fatalf("AuthTest: %v", err)
	}

	if id.User != "bgpbot" || id.UserID != "U1" || id.Team != "Tailscale" {
		t.Errorf("identity = %+v, want bgpbot/U1/Tailscale", id)
	}
	_, _, paths := f.snapshot()
	if !strings.HasSuffix(paths[0], "/auth.test") {
		t.Errorf("path = %q, want auth.test", paths[0])
	}
}

func TestAuthTestFailureIsAnError(t *testing.T) {
	f, c := newFakeSlack(t)
	f.replies = []string{`{"ok":false,"error":"invalid_auth"}`}

	if _, err := c.AuthTest(context.Background()); err == nil {
		t.Fatal("got nil error for invalid_auth")
	}
}

func TestNotInChannelErrorDoesNotInventAHandle(t *testing.T) {
	// Slack normalises the bot's handle (bgp-bot became bgpbot), so a
	// hardcoded name in the guidance sends the operator chasing a user that
	// does not exist.
	f, c := newFakeSlack(t)
	f.replies = []string{`{"ok":false,"error":"not_in_channel"}`}

	_, err := c.PostMessage(context.Background(), Message{Channel: "C1", Text: "hi"})

	if err == nil {
		t.Fatal("got nil error")
	}
	if strings.Contains(err.Error(), "@bgp-bot") {
		t.Errorf("error %q hardcodes a handle Slack may have renamed", err)
	}
}
