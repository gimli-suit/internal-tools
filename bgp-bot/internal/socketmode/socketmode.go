// Package socketmode receives Slack events over a Socket Mode WebSocket.
//
// Socket Mode is what lets the bot live entirely inside the tailnet: the
// connection is outbound, so there is no public request URL, no inbound
// firewall rule, and no reverse proxy.
//
// The rule that shapes this package: Slack redelivers any envelope that is
// not acknowledged within about three seconds. Handling a support request
// means calling a model, which takes far longer, so every envelope is
// acked the moment it arrives and the handler runs separately. Callers
// must therefore tolerate the occasional duplicate — Slack can still
// redeliver across a reconnect — and deduplicate on the event timestamp.
package socketmode

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/coder/websocket"
)

// APIBaseURL is Slack's Web API root.
const APIBaseURL = "https://slack.com/api"

// defaultReconnectDelay paces reconnection after a failure. Slack cycles
// connections routinely, so disconnects are normal rather than alarming.
const defaultReconnectDelay = 2 * time.Second

// pingInterval is how often the connection is probed while idle.
//
// There is deliberately no deadline on Read. A quiet channel produces no
// frames for hours, and Slack's own keepalive pings are answered inside
// the websocket library without ever surfacing as a read — so a read
// deadline does not detect a dead connection, it just severs a healthy
// one. Probing explicitly is what actually distinguishes the two.
const pingInterval = 30 * time.Second

// pingTimeout is how long a probe may take before the connection is
// treated as dead.
const pingTimeout = 10 * time.Second

// An Event is one Slack event, flattened to the fields the bot uses.
type Event struct {
	Type string // "message", "app_mention", "member_joined_channel", ...
	// Subtype distinguishes a person's message (empty) from the channel
	// bookkeeping Slack also delivers as "message": joins, leaves, edits,
	// deletions. Those cannot be replied to in a thread.
	Subtype  string
	Channel  string
	User     string
	Text     string
	TS       string // the message's own timestamp; unique per message
	ThreadTS string // set when the message is a thread reply
	BotID    string // set when another bot sent it

	// Raw is the full event object, for fields this struct omits.
	Raw json.RawMessage
}

// IsBot reports whether the event came from a bot rather than a person.
// Worth checking before replying: two bots in one channel can otherwise
// talk to each other indefinitely.
func (e Event) IsBot() bool { return e.BotID != "" }

// A Handler processes one event. It runs in its own goroutine, after the
// envelope has already been acked, and may take as long as it needs.
type Handler func(ctx context.Context, e Event)

// A Client maintains a Socket Mode connection.
type Client struct {
	AppToken       string
	APIBaseURL     string
	ReconnectDelay time.Duration
	HTTPClient     *http.Client
	Handler        Handler
}

// New returns a Client that delivers events to h.
func New(appToken string, h Handler) *Client {
	return &Client{
		AppToken:       appToken,
		APIBaseURL:     APIBaseURL,
		ReconnectDelay: defaultReconnectDelay,
		HTTPClient:     http.DefaultClient,
		Handler:        h,
	}
}

// Run connects and processes events until ctx is cancelled.
//
// It never returns an error for a connection problem: disconnects are a
// normal part of Socket Mode, and a bot that exits on one would need a
// supervisor to do what reconnecting does directly.
func (c *Client) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if err := c.session(ctx); err != nil && ctx.Err() == nil {
			log.Printf("socketmode: %v; reconnecting in %s", err, c.ReconnectDelay)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(c.ReconnectDelay):
		}
	}
}

// session opens one connection and reads it until it fails or is cycled.
func (c *Client) session(ctx context.Context) error {
	wsURL, err := c.open(ctx)
	if err != nil {
		return err
	}

	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPClient: c.HTTPClient})
	if err != nil {
		return fmt.Errorf("dialling %s: %w", wsURL, err)
	}
	defer conn.CloseNow()

	// Slack's frames carry whole events, which can be large.
	conn.SetReadLimit(1 << 20)

	// Cancelled by the keepalive when the connection stops answering,
	// which unblocks the read below.
	sessionCtx, endSession := context.WithCancel(ctx)
	defer endSession()
	go keepalive(sessionCtx, conn, endSession)

	for {
		_, data, err := conn.Read(sessionCtx)
		if err != nil {
			return fmt.Errorf("reading: %w", err)
		}
		if reconnect := c.handleFrame(ctx, conn, data); reconnect {
			return nil
		}
	}
}

// keepalive probes the connection until it stops answering, then ends
// the session so Run reconnects.
func keepalive(ctx context.Context, conn *websocket.Conn, end context.CancelFunc) {
	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pingCtx, cancel := context.WithTimeout(ctx, pingTimeout)
			err := conn.Ping(pingCtx)
			cancel()
			if err != nil {
				if ctx.Err() == nil {
					log.Printf("socketmode: connection stopped answering: %v", err)
				}
				end()
				return
			}
		}
	}
}

// frame is the Socket Mode envelope.
type frame struct {
	Type       string          `json:"type"`
	EnvelopeID string          `json:"envelope_id"`
	Reason     string          `json:"reason"`
	Payload    json.RawMessage `json:"payload"`
}

// handleFrame acks the envelope and dispatches it. It reports whether the
// connection should be cycled.
func (c *Client) handleFrame(ctx context.Context, conn *websocket.Conn, data []byte) bool {
	var f frame
	if err := json.Unmarshal(data, &f); err != nil {
		log.Printf("socketmode: undecodable frame: %v", err)
		return false
	}

	// Ack first, always, and before any work. Anything unacked comes back
	// in three seconds — including frame types this build does not know
	// about, which would otherwise be redelivered forever.
	if f.EnvelopeID != "" {
		ackCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := conn.Write(ackCtx, websocket.MessageText,
			[]byte(fmt.Sprintf(`{"envelope_id":%q}`, f.EnvelopeID)))
		cancel()
		if err != nil {
			log.Printf("socketmode: acking %s: %v", f.EnvelopeID, err)
		}
	}

	switch f.Type {
	case "disconnect":
		// Slack cycles connections for maintenance and says so first.
		log.Printf("socketmode: server asked us to reconnect (%s)", f.Reason)
		return true
	case "events_api":
		if e, ok := parseEvent(f.Payload); ok {
			go c.dispatch(ctx, e)
		}
	}
	return false
}

// dispatch runs the handler, surviving a panic in it.
//
// One malformed message must not take the ingress down for everyone: the
// alternative is that a single bad event stops the bot seeing any others.
func (c *Client) dispatch(ctx context.Context, e Event) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("socketmode: handler panicked on %s event %s: %v", e.Type, e.TS, r)
		}
	}()
	c.Handler(ctx, e)
}

// parseEvent pulls the inner event out of an events_api payload.
func parseEvent(payload json.RawMessage) (Event, bool) {
	var wrapper struct {
		Event json.RawMessage `json:"event"`
	}
	if err := json.Unmarshal(payload, &wrapper); err != nil || len(wrapper.Event) == 0 {
		return Event{}, false
	}

	var inner struct {
		Type     string `json:"type"`
		Subtype  string `json:"subtype"`
		Channel  string `json:"channel"`
		User     string `json:"user"`
		Text     string `json:"text"`
		TS       string `json:"ts"`
		ThreadTS string `json:"thread_ts"`
		BotID    string `json:"bot_id"`
	}
	if err := json.Unmarshal(wrapper.Event, &inner); err != nil {
		return Event{}, false
	}

	return Event{
		Type: inner.Type, Subtype: inner.Subtype, Channel: inner.Channel, User: inner.User,
		Text: inner.Text, TS: inner.TS, ThreadTS: inner.ThreadTS,
		BotID: inner.BotID, Raw: wrapper.Event,
	}, true
}

// open asks Slack for a WebSocket URL.
func (c *Client) open(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.APIBaseURL+"/apps.connections.open", nil)
	if err != nil {
		return "", fmt.Errorf("building apps.connections.open request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.AppToken)
	req.Header.Set("Content-type", "application/x-www-form-urlencoded")

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("calling apps.connections.open: %w", err)
	}
	defer resp.Body.Close()

	var result struct {
		OK    bool   `json:"ok"`
		URL   string `json:"url"`
		Error string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("decoding apps.connections.open: %w", err)
	}
	if !result.OK {
		return "", fmt.Errorf("apps.connections.open: %s", result.Error)
	}
	return result.URL, nil
}
