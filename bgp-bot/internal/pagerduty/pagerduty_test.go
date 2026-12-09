package pagerduty

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

type fakePD struct {
	mu sync.Mutex

	oncallsBody string
	userBody    string
	oncallsCode int
	userCode    int

	oncallsQuery url.Values
	userPath     string
	auth         string
	accept       string
}

func (f *fakePD) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.auth = r.Header.Get("Authorization")
		f.accept = r.Header.Get("Accept")

		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/oncalls"):
			f.oncallsQuery = r.URL.Query()
			if f.oncallsCode != 0 {
				w.WriteHeader(f.oncallsCode)
			}
			w.Write([]byte(f.oncallsBody))
		case strings.Contains(r.URL.Path, "/users/"):
			f.userPath = r.URL.Path
			if f.userCode != 0 {
				w.WriteHeader(f.userCode)
			}
			w.Write([]byte(f.userBody))
		default:
			http.NotFound(w, r)
		}
	}
}

func newFake(t *testing.T) (*fakePD, *Client) {
	t.Helper()
	f := &fakePD{
		oncallsBody: `{"oncalls":[{"escalation_level":1,"user":{"id":"PABC123","summary":"Brooks"}}]}`,
		userBody:    `{"user":{"id":"PABC123","name":"Brooks","email":"brooks@tailscale.com"}}`,
	}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	return f, &Client{HTTPClient: srv.Client(), APIToken: "pd-token", BaseURL: srv.URL}
}

func (f *fakePD) snapshot() (url.Values, string, string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.oncallsQuery, f.userPath, f.auth, f.accept
}

func TestCurrentOnCallReturnsNameAndEmail(t *testing.T) {
	// The name matters as well as the email: the bot addresses the on-call
	// by name in Slack and names them in the issue, and "brooks@..." reads
	// like a mail-merge failure.
	_, c := newFake(t)

	oc, err := c.CurrentOnCall(context.Background(), "P0A57NK")
	if err != nil {
		t.Fatalf("CurrentOnCall: %v", err)
	}

	if oc.Email != "brooks@tailscale.com" {
		t.Errorf("Email = %q", oc.Email)
	}
	if oc.Name != "Brooks" {
		t.Errorf("Name = %q, want Brooks", oc.Name)
	}
	if oc.ID != "PABC123" {
		t.Errorf("ID = %q, want PABC123", oc.ID)
	}
}

func TestCurrentOnCallQueriesTheRightScheduleAndAuthenticates(t *testing.T) {
	f, c := newFake(t)

	if _, err := c.CurrentOnCall(context.Background(), "P0A57NK"); err != nil {
		t.Fatalf("CurrentOnCall: %v", err)
	}

	q, userPath, auth, accept := f.snapshot()
	if got := q.Get("schedule_ids[]"); got != "P0A57NK" {
		t.Errorf("schedule_ids[] = %q, want P0A57NK", got)
	}
	if q.Get("since") == "" || q.Get("until") == "" {
		t.Errorf("missing since/until window: %v", q)
	}
	if auth != "Token token=pd-token" {
		t.Errorf("Authorization = %q", auth)
	}
	if !strings.Contains(accept, "version=2") {
		t.Errorf("Accept = %q, want the v2 PagerDuty media type", accept)
	}
	if !strings.HasSuffix(userPath, "/users/PABC123") {
		t.Errorf("user path = %q", userPath)
	}
}

func TestOnlyThePrimaryOnCallIsReturned(t *testing.T) {
	// A schedule can return several levels. Level 1 is the person actually
	// holding the pager; assigning work to a level-2 backup would route it
	// to someone who is not expecting it.
	f, c := newFake(t)
	f.oncallsBody = `{"oncalls":[
		{"escalation_level":2,"user":{"id":"PBACKUP","summary":"Backup"}},
		{"escalation_level":1,"user":{"id":"PABC123","summary":"Brooks"}}]}`

	oc, err := c.CurrentOnCall(context.Background(), "P0A57NK")
	if err != nil {
		t.Fatalf("CurrentOnCall: %v", err)
	}

	if oc.ID != "PABC123" {
		t.Errorf("ID = %q, want the level-1 on-call PABC123", oc.ID)
	}
}

func TestGapInTheScheduleIsDistinguishableFromAnError(t *testing.T) {
	// Nobody on call is a real state, not a failure. The caller should be
	// able to file the request unassigned and say so, rather than dropping
	// it because PagerDuty had a hole in the rota.
	f, c := newFake(t)
	f.oncallsBody = `{"oncalls":[]}`

	_, err := c.CurrentOnCall(context.Background(), "P0A57NK")

	if !errors.Is(err, ErrNoOneOnCall) {
		t.Errorf("err = %v, want it to wrap ErrNoOneOnCall", err)
	}
}

func TestOnlyBackupOnCallCountsAsNobody(t *testing.T) {
	f, c := newFake(t)
	f.oncallsBody = `{"oncalls":[{"escalation_level":3,"user":{"id":"PX","summary":"Backup"}}]}`

	_, err := c.CurrentOnCall(context.Background(), "P0A57NK")

	if !errors.Is(err, ErrNoOneOnCall) {
		t.Errorf("err = %v, want ErrNoOneOnCall when only backups are on call", err)
	}
}

func TestAPIFailureIsAnError(t *testing.T) {
	f, c := newFake(t)
	f.oncallsCode = http.StatusUnauthorized
	f.oncallsBody = `{"error":{"message":"Invalid API key"}}`

	_, err := c.CurrentOnCall(context.Background(), "P0A57NK")

	if err == nil {
		t.Fatal("got nil error from a 401")
	}
	if errors.Is(err, ErrNoOneOnCall) {
		t.Error("an API failure was reported as nobody being on call")
	}
}

func TestUserWithoutAnEmailIsAnError(t *testing.T) {
	f, c := newFake(t)
	f.userBody = `{"user":{"id":"PABC123","name":"Brooks"}}`

	if _, err := c.CurrentOnCall(context.Background(), "P0A57NK"); err == nil {
		t.Fatal("got nil error for an on-call user with no email")
	}
}
