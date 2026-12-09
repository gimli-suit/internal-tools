package intake

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bgp-bot/internal/config"
	"github.com/bgp-bot/internal/github"
	"github.com/bgp-bot/internal/slack"
	"github.com/bgp-bot/internal/socketmode"
)

var epoch = time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)

type fakeExtractor struct {
	mu       sync.Mutex
	drafts   []Draft // returned in order, last repeated
	calls    int
	lastConv string
	err      error
}

func (f *fakeExtractor) Extract(ctx context.Context, team config.Team, conversation string) (Draft, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastConv = conversation
	i := f.calls
	f.calls++
	if f.err != nil {
		return Draft{}, f.err
	}
	if i >= len(f.drafts) {
		i = len(f.drafts) - 1
	}
	return f.drafts[i], nil
}

type fakeFiler struct {
	mu    sync.Mutex
	filed []github.SupportRequest
	err   error
}

func (f *fakeFiler) CreateSupportRequest(ctx context.Context, r github.SupportRequest, assignee string) (github.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return github.Issue{}, f.err
	}
	f.filed = append(f.filed, r)
	return github.Issue{Number: 100 + len(f.filed), URL: fmt.Sprintf("https://github.com/tailscale/Billing/issues/%d", 100+len(f.filed))}, nil
}

func (f *fakeFiler) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.filed)
}

func (f *fakeFiler) last() github.SupportRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.filed[len(f.filed)-1]
}

type fakePoster struct {
	mu   sync.Mutex
	sent []slack.Message
}

func (p *fakePoster) PostMessage(ctx context.Context, m slack.Message) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent = append(p.sent, m)
	return "reply.ts", nil
}

func (p *fakePoster) texts() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, m := range p.sent {
		out = append(out, m.Text)
	}
	return out
}

type fakeOnCall struct {
	name string
	err  error
}

func (f fakeOnCall) CurrentOnCall(ctx context.Context, scheduleID string) (string, error) {
	return f.name, f.err
}

func billing() config.Team {
	return config.Team{
		Name: "billing",
		Slack: config.Slack{
			RequestChannel: "C04KZREG0DA",
			AlertsChannel:  "C0APRM6PLU9",
			UserGroup:      "S0AUFU55M9V",
		},
		PagerDuty: config.PagerDuty{ScheduleID: "P0A57NK"},
	}
}

func newHandler(t *testing.T, ex *fakeExtractor, fl *fakeFiler, po *fakePoster) *Handler {
	t.Helper()
	return &Handler{
		Extractor: ex, Filer: fl, Poster: po,
		OnCall:   fakeOnCall{name: "Brooks"},
		StateDir: t.TempDir(),
		Now:      func() time.Time { return epoch },
	}
}

func request(ts, text string) socketmode.Event {
	return socketmode.Event{
		Type: "message", Channel: "C04KZREG0DA", User: "U999", Text: text, TS: ts,
	}
}

func reply(ts, threadTS, text string) socketmode.Event {
	e := request(ts, text)
	e.ThreadTS = threadTS
	return e
}

func completeDraft() Draft {
	return Draft{
		Title: "Checkout failing for Acme", Severity: Sev2, Priority: P1,
		CustomerName: "Acme Corp", TailnetID: "acme.com", Description: "Card declined.",
	}
}

func incompleteDraft() Draft {
	d := completeDraft()
	d.CustomerName = ""
	d.TailnetID = ""
	return d
}

func TestCompleteRequestIsFiledImmediately(t *testing.T) {
	ex := &fakeExtractor{drafts: []Draft{completeDraft()}}
	fl, po := &fakeFiler{}, &fakePoster{}
	h := newHandler(t, ex, fl, po)

	if err := h.Handle(context.Background(), billing(), request("1.1", "Acme Corp acme.com checkout broken")); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	if fl.count() != 1 {
		t.Fatalf("filed %d issues, want 1", fl.count())
	}
	if got := strings.Join(po.texts(), "\n"); !strings.Contains(got, "issues/101") {
		t.Errorf("Slack reply does not link the issue: %s", got)
	}
}

func TestIncompleteRequestAsksInThreadAndFilesNothing(t *testing.T) {
	ex := &fakeExtractor{drafts: []Draft{incompleteDraft()}}
	fl, po := &fakeFiler{}, &fakePoster{}
	h := newHandler(t, ex, fl, po)

	if err := h.Handle(context.Background(), billing(), request("2.1", "billing seems broken")); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	if fl.count() != 0 {
		t.Errorf("filed %d issues, want 0 until the gaps are answered", fl.count())
	}
	if len(po.sent) != 1 {
		t.Fatalf("sent %d messages, want 1 asking for the gaps", len(po.sent))
	}
	ask := po.sent[0]
	if ask.ThreadTS != "2.1" {
		t.Errorf("asked outside the thread (thread_ts=%q); it would read as a new message", ask.ThreadTS)
	}
	for _, label := range []string{"Customer name", "Tailnet ID"} {
		if !strings.Contains(ask.Text, label) {
			t.Errorf("ask does not name the missing field %q: %s", label, ask.Text)
		}
	}
}

func TestAnsweringInThreadFilesTheRequest(t *testing.T) {
	ex := &fakeExtractor{drafts: []Draft{incompleteDraft(), completeDraft()}}
	fl, po := &fakeFiler{}, &fakePoster{}
	h := newHandler(t, ex, fl, po)
	ctx := context.Background()

	if err := h.Handle(ctx, billing(), request("3.1", "billing seems broken")); err != nil {
		t.Fatalf("first: %v", err)
	}
	if err := h.Handle(ctx, billing(), reply("3.2", "3.1", "Acme Corp, acme.com")); err != nil {
		t.Fatalf("reply: %v", err)
	}

	if fl.count() != 1 {
		t.Fatalf("filed %d issues, want 1 once the gaps were answered", fl.count())
	}
	if got := fl.last().CustomerName; got != "Acme Corp" {
		t.Errorf("filed with CustomerName = %q", got)
	}
}

func TestTheWholeThreadIsGivenToTheExtractor(t *testing.T) {
	// The answer alone ("Acme Corp, acme.com") is meaningless without the
	// original request, so the extractor must see both turns.
	ex := &fakeExtractor{drafts: []Draft{incompleteDraft(), completeDraft()}}
	h := newHandler(t, ex, &fakeFiler{}, &fakePoster{})
	ctx := context.Background()

	h.Handle(ctx, billing(), request("4.1", "checkout is broken"))
	h.Handle(ctx, billing(), reply("4.2", "4.1", "Acme Corp, acme.com"))

	ex.mu.Lock()
	defer ex.mu.Unlock()
	if !strings.Contains(ex.lastConv, "checkout is broken") {
		t.Errorf("extractor lost the original request:\n%s", ex.lastConv)
	}
	if !strings.Contains(ex.lastConv, "Acme Corp") {
		t.Errorf("extractor did not see the reply:\n%s", ex.lastConv)
	}
}

func TestDuplicateDeliveryDoesNotFileTwice(t *testing.T) {
	// Envelopes are acked before handling, so Slack can redeliver across a
	// reconnect. Filing the same request twice is worse than filing it
	// slowly.
	ex := &fakeExtractor{drafts: []Draft{completeDraft()}}
	fl := &fakeFiler{}
	h := newHandler(t, ex, fl, &fakePoster{})
	ctx := context.Background()

	e := request("5.1", "Acme Corp acme.com broken")
	h.Handle(ctx, billing(), e)
	h.Handle(ctx, billing(), e)

	if fl.count() != 1 {
		t.Errorf("filed %d issues for one redelivered event, want 1", fl.count())
	}
}

func TestBotMessagesAreIgnored(t *testing.T) {
	// Including the bot's own ask, which arrives back as an event. Without
	// this the bot answers itself in a loop.
	ex := &fakeExtractor{drafts: []Draft{completeDraft()}}
	fl := &fakeFiler{}
	h := newHandler(t, ex, fl, &fakePoster{})

	e := request("6.1", "I can file this, what is the Tailnet ID?")
	e.BotID = "B0CRJ8LFW5N"

	if err := h.Handle(context.Background(), billing(), e); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if ex.calls != 0 || fl.count() != 0 {
		t.Errorf("acted on a bot message: %d extractions, %d issues", ex.calls, fl.count())
	}
}

func TestMessagesOutsideTheRequestChannelAreIgnored(t *testing.T) {
	ex := &fakeExtractor{drafts: []Draft{completeDraft()}}
	h := newHandler(t, ex, &fakeFiler{}, &fakePoster{})

	e := request("7.1", "something")
	e.Channel = "C-SOMEWHERE-ELSE"

	h.Handle(context.Background(), billing(), e)

	if ex.calls != 0 {
		t.Errorf("extracted from a message outside the request channel")
	}
}

func TestRepliesInUntrackedThreadsAreIgnored(t *testing.T) {
	// Ordinary conversation in a thread the bot was never asked about must
	// not become a support request.
	ex := &fakeExtractor{drafts: []Draft{completeDraft()}}
	h := newHandler(t, ex, &fakeFiler{}, &fakePoster{})

	h.Handle(context.Background(), billing(), reply("8.2", "8.1-unknown", "thanks!"))

	if ex.calls != 0 {
		t.Errorf("treated a reply in an untracked thread as a request")
	}
}

func TestPendingRequestsSurviveARestart(t *testing.T) {
	dir := t.TempDir()
	ex := &fakeExtractor{drafts: []Draft{incompleteDraft(), completeDraft()}}
	fl, po := &fakeFiler{}, &fakePoster{}

	first := &Handler{Extractor: ex, Filer: fl, Poster: po,
		OnCall: fakeOnCall{name: "Brooks"}, StateDir: dir, Now: func() time.Time { return epoch }}
	if err := first.Handle(context.Background(), billing(), request("9.1", "broken")); err != nil {
		t.Fatalf("first: %v", err)
	}

	// New process, same state directory.
	second := &Handler{Extractor: ex, Filer: fl, Poster: po,
		OnCall: fakeOnCall{name: "Brooks"}, StateDir: dir, Now: func() time.Time { return epoch }}
	if err := second.Handle(context.Background(), billing(), reply("9.2", "9.1", "Acme Corp, acme.com")); err != nil {
		t.Fatalf("after restart: %v", err)
	}

	if fl.count() != 1 {
		t.Errorf("filed %d issues; the pending request did not survive the restart", fl.count())
	}
}

func TestFilingFailureKeepsTheRequestPending(t *testing.T) {
	// Otherwise a GitHub outage silently drops the request: the thread is
	// marked handled and nobody ever hears about it again.
	ex := &fakeExtractor{drafts: []Draft{completeDraft()}}
	fl := &fakeFiler{err: fmt.Errorf("github is down")}
	po := &fakePoster{}
	h := newHandler(t, ex, fl, po)
	ctx := context.Background()

	if err := h.Handle(ctx, billing(), request("10.1", "Acme Corp acme.com broken")); err == nil {
		t.Fatal("got nil error when filing failed")
	}

	// A later reply in the same thread should retry rather than be ignored.
	fl.mu.Lock()
	fl.err = nil
	fl.mu.Unlock()
	if err := h.Handle(ctx, billing(), reply("10.2", "10.1", "still broken")); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if fl.count() != 1 {
		t.Errorf("filed %d issues on retry, want 1", fl.count())
	}
}

func TestSlackReplyNamesTheOnCall(t *testing.T) {
	ex := &fakeExtractor{drafts: []Draft{completeDraft()}}
	po := &fakePoster{}
	h := newHandler(t, ex, &fakeFiler{}, po)

	h.Handle(context.Background(), billing(), request("11.1", "Acme Corp acme.com broken"))

	got := strings.Join(po.texts(), "\n")
	if !strings.Contains(got, "Brooks") {
		t.Errorf("reply does not name the on-call: %s", got)
	}
	if !strings.Contains(got, "S0AUFU55M9V") {
		t.Errorf("reply does not ping the BGP user group: %s", got)
	}
}

func TestOnCallLookupFailureDoesNotBlockFiling(t *testing.T) {
	// Knowing who is on call is a nicety; capturing the request is the job.
	ex := &fakeExtractor{drafts: []Draft{completeDraft()}}
	fl, po := &fakeFiler{}, &fakePoster{}
	h := newHandler(t, ex, fl, po)
	h.OnCall = fakeOnCall{err: fmt.Errorf("pagerduty unreachable")}

	if err := h.Handle(context.Background(), billing(), request("12.1", "Acme Corp acme.com broken")); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if fl.count() != 1 {
		t.Errorf("filed %d issues, want 1 despite the PagerDuty failure", fl.count())
	}
}

func TestIssuesAreFiledUnassigned(t *testing.T) {
	// The team assigns during manual triage; the bot never guesses a
	// GitHub login from an email.
	ex := &fakeExtractor{drafts: []Draft{completeDraft()}}
	fl := &fakeFiler{}
	h := newHandler(t, ex, fl, &fakePoster{})

	h.Handle(context.Background(), billing(), request("13.1", "Acme Corp acme.com broken"))

	if h.lastAssignee != "" {
		t.Errorf("filed with assignee %q, want unassigned", h.lastAssignee)
	}
}
