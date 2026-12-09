package socketmode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakeSlack serves apps.connections.open and the WebSocket behind it.
type fakeSlack struct {
	mu sync.Mutex

	opens    int      // apps.connections.open calls
	conns    int      // accepted websocket connections
	acks     []string // envelope IDs the client acked
	ackCh    chan string
	openErr  string   // non-empty makes apps.connections.open fail
	sendOnce [][]byte // frames to send on the first connection
	sendNext [][]byte // frames to send on every later connection
	// closeAfterSend drops the connection once the frames are written,
	// simulating a network failure rather than a graceful disconnect.
	closeAfterSend bool
	wsURL          string
	apiURL         string
}

func newFakeSlack(t *testing.T) *fakeSlack {
	t.Helper()
	f := &fakeSlack{ackCh: make(chan string, 32)}

	ws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()

		f.mu.Lock()
		f.conns++
		n := f.conns
		frames := f.sendNext
		if n == 1 {
			frames = f.sendOnce
		}
		drop := f.closeAfterSend
		f.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		c.Write(ctx, websocket.MessageText, []byte(`{"type":"hello","num_connections":1}`))
		for _, fr := range frames {
			if err := c.Write(ctx, websocket.MessageText, fr); err != nil {
				return
			}
		}
		if drop {
			// Let any ack land, then vanish without a close handshake.
			time.Sleep(50 * time.Millisecond)
			return
		}
		// Read acks until the client goes away or the deadline passes.
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var ack struct {
				EnvelopeID string `json:"envelope_id"`
			}
			if json.Unmarshal(data, &ack) == nil && ack.EnvelopeID != "" {
				f.mu.Lock()
				f.acks = append(f.acks, ack.EnvelopeID)
				f.mu.Unlock()
				select {
				case f.ackCh <- ack.EnvelopeID:
				default:
				}
			}
		}
	}))
	t.Cleanup(ws.Close)
	f.wsURL = "ws" + strings.TrimPrefix(ws.URL, "http")

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.opens++
		errMsg := f.openErr
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if errMsg != "" {
			fmt.Fprintf(w, `{"ok":false,"error":%q}`, errMsg)
			return
		}
		fmt.Fprintf(w, `{"ok":true,"url":%q}`, f.wsURL)
	}))
	t.Cleanup(api.Close)
	f.apiURL = api.URL
	return f
}

func (f *fakeSlack) counts() (int, int, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opens, f.conns, append([]string(nil), f.acks...)
}

func eventFrame(envelopeID, eventType, text string) []byte {
	b, _ := json.Marshal(map[string]any{
		"type":        "events_api",
		"envelope_id": envelopeID,
		"payload": map[string]any{
			"event": map[string]any{
				"type": eventType, "text": text,
				"channel": "C04KZREG0DA", "user": "U123", "ts": "1700000000.000100",
			},
		},
	})
	return b
}

func newClient(t *testing.T, f *fakeSlack, h Handler) *Client {
	t.Helper()
	c := New("xapp-test", h)
	c.APIBaseURL = f.apiURL
	c.ReconnectDelay = 10 * time.Millisecond
	return c
}

func runFor(t *testing.T, c *Client, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	c.Run(ctx)
}

func TestEventIsDeliveredToTheHandler(t *testing.T) {
	f := newFakeSlack(t)
	f.sendOnce = [][]byte{eventFrame("env-1", "message", "billing is broken")}

	var got []Event
	var mu sync.Mutex
	c := newClient(t, f, func(ctx context.Context, e Event) {
		mu.Lock()
		got = append(got, e)
		mu.Unlock()
	})

	runFor(t, c, 400*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(got) == 0 {
		t.Fatal("handler never saw the event")
	}
	if got[0].Type != "message" || got[0].Text != "billing is broken" {
		t.Errorf("event = %+v", got[0])
	}
	if got[0].Channel != "C04KZREG0DA" || got[0].User != "U123" {
		t.Errorf("event lost its channel or user: %+v", got[0])
	}
}

func TestEnvelopeIsAckedEvenWhileTheHandlerIsStillWorking(t *testing.T) {
	// Slack redelivers anything unacked within three seconds, and this
	// handler makes model calls that take far longer. Acking must not wait
	// on the work, or every request would be processed repeatedly.
	f := newFakeSlack(t)
	f.sendOnce = [][]byte{eventFrame("env-slow", "message", "hello")}

	release := make(chan struct{})
	c := newClient(t, f, func(ctx context.Context, e Event) {
		<-release // handler blocks indefinitely
	})

	done := make(chan struct{})
	go func() { defer close(done); runFor(t, c, 2*time.Second) }()

	select {
	case id := <-f.ackCh:
		if id != "env-slow" {
			t.Errorf("acked %q, want env-slow", id)
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("envelope was not acked while the handler was still running")
	}
	close(release)
	<-done
}

func TestEveryEnvelopeIsAcked(t *testing.T) {
	f := newFakeSlack(t)
	f.sendOnce = [][]byte{
		eventFrame("env-1", "message", "one"),
		eventFrame("env-2", "message", "two"),
		eventFrame("env-3", "app_mention", "three"),
	}

	c := newClient(t, f, func(ctx context.Context, e Event) {})
	runFor(t, c, 500*time.Millisecond)

	_, _, acks := f.counts()
	for _, want := range []string{"env-1", "env-2", "env-3"} {
		if !contains(acks, want) {
			t.Errorf("acks = %v, missing %s", acks, want)
		}
	}
}

func TestAPanickingHandlerStillAcksAndKeepsRunning(t *testing.T) {
	// One malformed message must not take down the ingress for everyone.
	f := newFakeSlack(t)
	f.sendOnce = [][]byte{
		eventFrame("env-boom", "message", "boom"),
		eventFrame("env-after", "message", "after"),
	}

	c := newClient(t, f, func(ctx context.Context, e Event) {
		if e.Text == "boom" {
			panic("handler exploded")
		}
	})
	runFor(t, c, 600*time.Millisecond)

	_, _, acks := f.counts()
	if !contains(acks, "env-after") {
		t.Errorf("acks = %v; a panic in one handler stopped later events", acks)
	}
}

func TestConnectionDropIsReconnected(t *testing.T) {
	// A network failure, not a graceful disconnect: the server vanishes
	// without a close handshake, which is the common real-world case.
	f := newFakeSlack(t)
	f.closeAfterSend = true
	f.sendOnce = [][]byte{eventFrame("env-1", "message", "one")}
	f.sendNext = [][]byte{}

	c := newClient(t, f, func(ctx context.Context, e Event) {})
	runFor(t, c, 600*time.Millisecond)

	opens, conns, _ := f.counts()
	if conns < 2 {
		t.Errorf("made %d connections, want at least 2 (it should reconnect)", conns)
	}
	if opens < 2 {
		t.Errorf("called apps.connections.open %d times, want one per connection", opens)
	}
}

func TestDisconnectFrameTriggersReconnect(t *testing.T) {
	// Slack sends this before cycling a connection for maintenance.
	f := newFakeSlack(t)
	f.sendOnce = [][]byte{[]byte(`{"type":"disconnect","reason":"refresh_requested"}`)}

	c := newClient(t, f, func(ctx context.Context, e Event) {})
	runFor(t, c, 500*time.Millisecond)

	_, conns, _ := f.counts()
	if conns < 2 {
		t.Errorf("made %d connections, want a reconnect after disconnect", conns)
	}
}

func TestHelloAndUnknownFramesAreNotDeliveredAsEvents(t *testing.T) {
	f := newFakeSlack(t)
	f.sendOnce = [][]byte{
		[]byte(`{"type":"hello","num_connections":1}`),
		[]byte(`{"type":"something_new","envelope_id":"env-x"}`),
	}

	var count int
	var mu sync.Mutex
	c := newClient(t, f, func(ctx context.Context, e Event) {
		mu.Lock()
		count++
		mu.Unlock()
	})
	runFor(t, c, 400*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if count != 0 {
		t.Errorf("handler ran %d times for non-event frames", count)
	}
	// An unrecognised envelope is still acked: leaving it unacked makes
	// Slack redeliver something we will never handle.
	if _, _, acks := f.counts(); !contains(acks, "env-x") {
		t.Errorf("acks = %v, want the unknown envelope acked anyway", acks)
	}
}

func TestOpenFailureIsRetriedNotFatal(t *testing.T) {
	f := newFakeSlack(t)
	f.openErr = "ratelimited"

	c := newClient(t, f, func(ctx context.Context, e Event) {})
	runFor(t, c, 300*time.Millisecond)

	if opens, _, _ := f.counts(); opens < 2 {
		t.Errorf("called apps.connections.open %d times; a transient failure should be retried", opens)
	}
}

func contains(hay []string, needle string) bool {
	for _, h := range hay {
		if h == needle {
			return true
		}
	}
	return false
}
