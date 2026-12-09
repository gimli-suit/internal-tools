package intake

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/bgp-bot/internal/config"
	"github.com/bgp-bot/internal/github"
	"github.com/bgp-bot/internal/slack"
	"github.com/bgp-bot/internal/socketmode"
)

// maxSeen bounds the deduplication set. Each entry is a message
// timestamp; a few thousand covers far more redelivery than Slack will
// ever do, and keeps the state file small.
const maxSeen = 2000

// An Extractor turns a conversation into a draft support request.
// Backed by the model, which runs in the agent process.
type Extractor interface {
	Extract(ctx context.Context, team config.Team, conversation string) (Draft, error)
}

// A Filer creates the issue.
type Filer interface {
	CreateSupportRequest(ctx context.Context, r github.SupportRequest, assignee string) (github.Issue, error)
}

// A Poster replies in Slack.
type Poster interface {
	PostMessage(ctx context.Context, m slack.Message) (string, error)
}

// An OnCallResolver names whoever currently holds the pager.
type OnCallResolver interface {
	CurrentOnCall(ctx context.Context, scheduleID string) (string, error)
}

// A Pending is a request waiting for information the requester has not
// supplied yet.
type Pending struct {
	Channel   string    `json:"channel"`
	ThreadTS  string    `json:"thread_ts"`
	Requester string    `json:"requester"`
	Turns     []Turn    `json:"turns"` // the exchange so far, oldest first
	Missing   []string  `json:"missing"`
	AskedAt   time.Time `json:"asked_at"`
	// Declined records that the author said they did not want an issue.
	// Kept rather than deleted so the bot stays quiet for the rest of the
	// conversation instead of asking again on the next reply.
	Declined bool `json:"declined,omitempty"`
}

// A Turn is one side of the exchange. The bot's own questions are
// included because "yes" means nothing without the question it answers.
type Turn struct {
	Bot  bool   `json:"bot"`
	Text string `json:"text"`
}

// transcript renders the exchange for the model.
func transcript(turns []Turn) string {
	var b strings.Builder
	for _, t := range turns {
		who := "them"
		if t.Bot {
			who = "you (the bot)"
		}
		fmt.Fprintf(&b, "%s: %s\n", who, t.Text)
	}
	return b.String()
}

// state is what survives a restart.
type state struct {
	Pending map[string]Pending `json:"pending"` // keyed by thread timestamp
	Seen    []string           `json:"seen"`    // handled event timestamps
}

// A Handler turns Slack messages into filed support requests.
//
// The flow is deliberately conversational: the template requires a
// customer name and tailnet ID, a Slack message usually has neither, and
// the bot never invents them. So it asks, remembers, and files once
// answered.
type Handler struct {
	Extractor Extractor
	Filer     Filer
	Poster    Poster
	OnCall    OnCallResolver
	StateDir  string
	// Now is overridable in tests.
	Now func() time.Time

	mu sync.Mutex
	// lastAssignee records what was passed to the Filer, for tests.
	lastAssignee string
}

func (h *Handler) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

var unsafeInName = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

func (h *Handler) statePath(team string) string {
	safe := strings.Trim(unsafeInName.ReplaceAllString(team, "_"), "_")
	if safe == "" {
		safe = "unnamed"
	}
	return filepath.Join(h.StateDir, "intake-"+safe+".json")
}

// Handle processes one Slack event for a team.
func (h *Handler) Handle(ctx context.Context, team config.Team, e socketmode.Event) error {
	if !isRequestCandidate(e) || e.Channel != team.Slack.RequestChannel {
		return nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	st := h.load(team.Name)

	// Envelopes are acked before handling, so Slack can redeliver across a
	// reconnect. Filing one request twice is worse than filing it slowly.
	if seen(st.Seen, e.TS) {
		return nil
	}

	threadKey := e.ThreadTS
	isReply := threadKey != ""
	if !isReply {
		threadKey = e.TS
	}

	pending, tracked := st.Pending[threadKey]
	if isReply && !tracked {
		// Ordinary conversation in a thread the bot was never asked
		// about. Not a support request.
		return nil
	}

	if pending.Declined {
		// Told no already. Saying nothing more is the whole point.
		st.Seen = remember(st.Seen, e.TS)
		return h.save(team.Name, st)
	}

	turns := append(pending.Turns, Turn{Text: e.Text})

	draft, err := h.Extractor.Extract(ctx, team, transcript(turns))
	if err != nil {
		return fmt.Errorf("intake: extracting request in %s: %w", threadKey, err)
	}
	draft.Normalize()

	// Chatter: a reaction, a thank-you, an aside. Judged only for messages
	// that start a thread — once the bot has asked something, a terse reply
	// is an answer, and discarding it would strand the request.
	if draft.NotARequest && !tracked {
		st.Seen = remember(st.Seen, e.TS)
		return h.save(team.Name, st)
	}

	save := func(p Pending) error {
		st.Pending[threadKey] = p
		st.Seen = remember(st.Seen, e.TS)
		return h.save(team.Name, st)
	}
	// ask posts in-thread and records the bot's turn, so the model sees
	// its own question next to whatever answers it.
	//
	// It refuses to repeat itself. If the last thing the bot said in this
	// thread was the same question, asking again achieves nothing and the
	// exchange becomes a loop — which is exactly what happened when a
	// field the handler branched on was missing from the model's schema.
	// Staying quiet leaves the thread pending, so it surfaces in the
	// end-of-day summary for a human instead of filling the channel.
	ask := func(text string, p Pending) error {
		if lastBotTurn(p.Turns) == text {
			return save(p)
		}
		if _, err := h.Poster.PostMessage(ctx, slack.Message{
			Channel: e.Channel, ThreadTS: threadKey, Text: text,
		}); err != nil {
			// Not recorded: an unasked question must be retried, not
			// silently treated as asked.
			return fmt.Errorf("intake: replying in %s: %w", threadKey, err)
		}
		p.Turns = append(p.Turns, Turn{Bot: true, Text: text})
		return save(p)
	}

	base := Pending{
		Channel: e.Channel, ThreadTS: threadKey, Requester: e.User,
		Turns: turns, AskedAt: h.now(),
	}

	switch draft.WantsIssue {
	case WantsNo:
		// Acknowledged rather than ignored, so the author knows the bot
		// heard them and will not keep asking.
		base.Declined = true
		return ask("Understood — I won't open an issue. Shout if you change your mind.", base)

	case WantsYes:
		// Fall through to filing.

	default: // WantsUnstated
		return ask(confirmText(), base)
	}

	if missing := draft.Missing(); len(missing) > 0 {
		base.Missing = missing
		return ask(askText(missing), base)
	}

	// Knowing who is on call is a nicety; capturing the request is the
	// job, so a PagerDuty failure must not block filing.
	onCall := ""
	if h.OnCall != nil && team.PagerDuty.ScheduleID != "" {
		if name, err := h.OnCall.CurrentOnCall(ctx, team.PagerDuty.ScheduleID); err == nil {
			onCall = name
		}
	}

	h.lastAssignee = "" // filed unassigned; the team assigns during triage
	issue, err := h.Filer.CreateSupportRequest(ctx, github.SupportRequest{
		Title:        draft.Title,
		Severity:     draft.Severity,
		Priority:     draft.Priority,
		CustomerName: draft.CustomerName,
		TailnetID:    draft.TailnetID,
		Description:  draft.Description,
		SlackLink:    slackLink(e.Channel, threadKey),
		Requester:    "<@" + e.User + ">",
	}, h.lastAssignee)
	if err != nil {
		// Left pending and unseen so the next message in the thread
		// retries. Marking it handled would drop the request during a
		// GitHub outage.
		st.Pending[threadKey] = base
		h.save(team.Name, st)
		return fmt.Errorf("intake: filing request from %s: %w", threadKey, err)
	}

	if _, err := h.Poster.PostMessage(ctx, slack.Message{
		Channel: e.Channel, ThreadTS: threadKey, Text: filedText(issue, onCall, team),
	}); err != nil {
		delete(st.Pending, threadKey)
		st.Seen = remember(st.Seen, e.TS)
		h.save(team.Name, st)
		return fmt.Errorf("intake: filed %s but could not reply in Slack: %w", issue.URL, err)
	}

	delete(st.Pending, threadKey)
	st.Seen = remember(st.Seen, e.TS)
	return h.save(team.Name, st)
}

// lastBotTurn returns the bot's most recent message in the thread.
func lastBotTurn(turns []Turn) string {
	for i := len(turns) - 1; i >= 0; i-- {
		if turns[i].Bot {
			return turns[i].Text
		}
	}
	return ""
}

// confirmText asks whether the author wants this tracked.
func confirmText() string {
	return "Would you like me to open an issue for the Billing team to work on, " +
		"or is this something that doesn't need one?"
}

// isRequestCandidate reports whether an event could be a person asking
// for help.
//
// Slack delivers far more than people talking. Joins and leaves arrive as
// messages with a subtype and cannot be replied to in a thread at all;
// member_joined_channel has no timestamp, so it can be neither
// deduplicated nor threaded. Both reached the handler in the first live
// run and produced errors and junk state.
func isRequestCandidate(e socketmode.Event) bool {
	switch {
	case e.Type != "message":
		return false // member_joined_channel, reaction_added, ...
	case e.Subtype != "":
		return false // channel_join, message_changed, message_deleted, ...
	case e.IsBot() || e.User == "":
		return false // including the bot's own questions coming back
	case e.TS == "":
		return false // cannot be deduplicated or threaded
	case strings.TrimSpace(e.Text) == "":
		return false
	}
	return true
}

// askText asks for exactly what is missing, using the template's own
// labels so the requester recognises the fields.
func askText(missing []string) string {
	var b strings.Builder
	b.WriteString("Thanks — I can file this with the Billing team. ")
	if len(missing) == 1 {
		fmt.Fprintf(&b, "I just need the *%s* first.", missing[0])
	} else {
		b.WriteString("I just need a couple of details first:\n")
		for _, m := range missing {
			fmt.Fprintf(&b, "• *%s*\n", m)
		}
	}
	b.WriteString("\nReply in this thread and I'll open the issue.")
	return b.String()
}

// filedText confirms the issue and points at whoever will see it.
func filedText(issue github.Issue, onCall string, team config.Team) string {
	var b strings.Builder
	fmt.Fprintf(&b, ":white_check_mark: Filed as <%s|#%d>.", issue.URL, issue.Number)
	if team.Slack.UserGroup != "" {
		fmt.Fprintf(&b, " <!subteam^%s>", team.Slack.UserGroup)
	}
	if onCall != "" {
		fmt.Fprintf(&b, " — *%s* is on call and will triage it.", onCall)
	} else {
		b.WriteString(" — ready for triage.")
	}
	return b.String()
}

// slackLink builds a permalink-shaped URL to the thread.
func slackLink(channel, ts string) string {
	return fmt.Sprintf("https://tailscale.slack.com/archives/%s/p%s", channel, strings.Replace(ts, ".", "", 1))
}

func seen(list []string, ts string) bool {
	for _, s := range list {
		if s == ts {
			return true
		}
	}
	return false
}

// remember appends ts, trimming the oldest entries past maxSeen.
func remember(list []string, ts string) []string {
	list = append(list, ts)
	if len(list) > maxSeen {
		list = list[len(list)-maxSeen:]
	}
	return list
}

// load reads the team's intake state, starting empty if it is absent or
// unreadable. A corrupt file must not wedge intake permanently.
func (h *Handler) load(team string) state {
	st := state{Pending: map[string]Pending{}}
	data, err := os.ReadFile(h.statePath(team))
	if err != nil {
		return st
	}
	var loaded state
	if err := json.Unmarshal(data, &loaded); err != nil {
		return st
	}
	if loaded.Pending == nil {
		loaded.Pending = map[string]Pending{}
	}
	return loaded
}

// save writes the state atomically.
func (h *Handler) save(team string, st state) error {
	path := h.statePath(team)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("intake: creating state directory: %w", err)
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("intake: encoding state: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".intake-*.tmp")
	if err != nil {
		return fmt.Errorf("intake: creating temp state file: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("intake: writing state: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("intake: syncing state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("intake: closing state: %w", err)
	}
	return os.Rename(tmp.Name(), path)
}

// PendingRequests returns the threads still waiting on an answer, for the
// end-of-day summary. A request nobody replies to is never filed, so this
// is what keeps it from vanishing.
//
// Declined threads are excluded. They remain tracked so the bot stays
// quiet in them, but "I do not want an issue" is a settled outcome, not
// an outstanding request, and listing it would make the summary read as
// though work were going unattended.
func (h *Handler) PendingRequests(team string) []Pending {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.load(team)
	out := make([]Pending, 0, len(st.Pending))
	for _, p := range st.Pending {
		if p.Declined {
			continue
		}
		out = append(out, p)
	}
	return out
}
