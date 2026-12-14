package arcade

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// SSEFrame is one status frame received on GET /events.
type SSEFrame struct {
	ID     string    `json:"id"`
	Event  string    `json:"event"`
	TxID   string    `json:"txid"`
	Status string    `json:"txStatus"`
	At     time.Time `json:"at"`
}

// SSEListener holds one token-scoped subscription to arcade's /events stream and keeps every
// frame it receives. Scenarios use it to assert what a subscriber was actually told, which is a
// different question from what GET /tx answers afterwards: a status that was never pushed is
// invisible to a wallet that only listens.
type SSEListener struct {
	Token  string
	cancel context.CancelFunc

	ready chan struct{} // closed when the first line of the body arrives
	done  chan struct{} // closed when the stream ends

	mu     sync.Mutex
	frames []SSEFrame
	err    error
	open   bool
}

// ListenSSE connects to <eventsURL>/events?callbackToken=<token> and records frames until life
// ends or Close is called. setup bounds only the connection and readiness wait; life bounds
// the stream, which outlives the step that opened it.
//
// It returns once the subscription is registered, so a submit issued afterwards cannot race it.
// Response headers do not prove that: arcade flushes them before registering the subscriber.
// Everything arcade writes on the body (catchup frames, a gap event, the 15 s keepalive) comes
// after registration, so the first line of the body is the readiness barrier. For a token with
// nothing to catch up on that is the first keepalive, so this can take up to 15 s.
func ListenSSE(setup, life context.Context, eventsURL, token string) (*SSEListener, error) {
	if eventsURL == "" {
		return nil, fmt.Errorf("arcade events URL not configured")
	}
	ctx, cancel := context.WithCancel(life)
	// Abandoning setup (step deadline, Abort) must also unblock a server that stalls before
	// its headers, so it cancels the request rather than just giving up on the wait.
	stop := context.AfterFunc(setup, cancel)
	defer stop()
	u := strings.TrimRight(eventsURL, "/") + "/events?callbackToken=" + url.QueryEscape(token)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	// No client timeout: this is a stream. ctx bounds its lifetime.
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("GET %s: %w", u, err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		cancel()
		return nil, fmt.Errorf("GET %s: HTTP %d", u, resp.StatusCode)
	}
	l := &SSEListener{Token: token, cancel: cancel, open: true, ready: make(chan struct{}), done: make(chan struct{})}
	go l.read(resp.Body)
	select {
	case <-l.ready:
		return l, nil
	case <-l.done:
		_, rerr := l.Open()
		cancel()
		return nil, fmt.Errorf("GET %s: stream ended before the subscription was ready: %v", u, rerr)
	case <-setup.Done():
		cancel()
		return nil, fmt.Errorf("GET %s: waiting for the subscription to be ready: %w", u, setup.Err())
	}
}

func (l *SSEListener) read(body io.ReadCloser) {
	defer close(l.done)
	defer body.Close()
	var readyOnce sync.Once
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	var id, event string
	var data strings.Builder
	flush := func() {
		if data.Len() > 0 {
			var doc struct {
				TxID   string `json:"txid"`
				Status string `json:"txStatus"`
			}
			if json.Unmarshal([]byte(data.String()), &doc) == nil && doc.TxID != "" {
				l.mu.Lock()
				l.frames = append(l.frames, SSEFrame{ID: id, Event: event, TxID: doc.TxID, Status: doc.Status, At: time.Now()})
				l.mu.Unlock()
			}
		}
		id, event = "", ""
		data.Reset()
	}
	for sc.Scan() {
		readyOnce.Do(func() { close(l.ready) })
		line := sc.Text()
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, ":"): // comment / keepalive
		case strings.HasPrefix(line, "id:"):
			id = strings.TrimSpace(line[3:])
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(line[6:])
		case strings.HasPrefix(line, "data:"):
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	flush()
	l.mu.Lock()
	l.err = sc.Err()
	l.open = false
	l.mu.Unlock()
}

// Frames returns the frames received for txid so far ("" = every frame), in arrival order.
func (l *SSEListener) Frames(txid string) []SSEFrame {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []SSEFrame
	for _, f := range l.frames {
		if txid == "" || f.TxID == txid {
			out = append(out, f)
		}
	}
	return out
}

// Statuses lists the statuses pushed for txid, in arrival order.
func (l *SSEListener) Statuses(txid string) []string {
	var out []string
	for _, f := range l.Frames(txid) {
		out = append(out, f.Status)
	}
	return out
}

// Before reports whether the first frame for txid at status arrived ahead of the first at
// later. Both must have arrived: an order is only established once the later one is seen.
func (l *SSEListener) Before(txid, status, later string) bool {
	first, firstLater := -1, -1
	for i, s := range l.Statuses(txid) {
		if s == status && first < 0 {
			first = i
		}
		if s == later && firstLater < 0 {
			firstLater = i
		}
	}
	return first >= 0 && firstLater >= 0 && first < firstLater
}

// Seen reports whether a frame carrying txid at status has arrived.
func (l *SSEListener) Seen(txid, status string) bool {
	for _, f := range l.Frames(txid) {
		if f.Status == status {
			return true
		}
	}
	return false
}

// Open reports whether the stream is still connected, and the read error if it ended.
func (l *SSEListener) Open() (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.open, l.err
}

// Close ends the subscription.
func (l *SSEListener) Close() { l.cancel() }

// Wait blocks until the stream has ended.
func (l *SSEListener) Wait() { <-l.done }
