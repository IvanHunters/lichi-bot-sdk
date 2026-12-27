package lichibot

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
)

// mockBot is a minimal Bot API server: sendMessage returns an incrementing
// message id and records the created text; editMessageText records the latest
// text for a message id. It lets the stream test assert the exact create/edit
// traffic without a full server.
type mockBot struct {
	mu       sync.Mutex
	nextID   int
	created  []string          // text of each sendMessage, in order
	latest   map[string]string // message id -> latest text (create or edit)
	threadOf map[string]string // message id -> thread_root it was created with
}

func newMockBot(t *testing.T) (*mockBot, *Client) {
	t.Helper()
	m := &mockBot{latest: map[string]string{}, threadOf: map[string]string{}}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		var req struct {
			MessageID  string `json:"message_id"`
			Text       string `json:"text"`
			ThreadRoot string `json:"thread_root"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		defer m.mu.Unlock()
		switch method {
		case "sendMessage":
			m.nextID++
			id := fmt.Sprintf("m%d", m.nextID)
			m.created = append(m.created, req.Text)
			m.latest[id] = req.Text
			m.threadOf[id] = req.ThreadRoot
			writeOK(w, map[string]any{"message_id": id, "text": req.Text})
		case "editMessageText":
			m.latest[req.MessageID] = req.Text
			writeOK(w, map[string]any{"message_id": req.MessageID, "text": req.Text})
		default:
			writeOK(w, map[string]any{})
		}
	}))
	t.Cleanup(ts.Close)
	return m, New(ts.URL, "botuid:secret")
}

func writeOK(w http.ResponseWriter, result any) {
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
}

// TestStream_CreateThenEdit: a stream creates exactly one message and then edits
// it in place as more text arrives, ending with the full text.
func TestStream_CreateThenEdit(t *testing.T) {
	m, c := newMockBot(t)
	ctx := context.Background()
	s := c.SendMessageStream("user1")
	s.interval = 0 // commit on every write for determinism

	for _, chunk := range []string{"Hello", ", ", "streaming", " world"} {
		if err := s.Write(ctx, chunk); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	if err := s.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.created) != 1 {
		t.Fatalf("created %d messages, want 1 (%q)", len(m.created), m.created)
	}
	if got := m.latest["m1"]; got != "Hello, streaming world" {
		t.Fatalf("final text = %q, want %q", got, "Hello, streaming world")
	}
}

// TestStream_EmptyCloseSendsNothing: closing a stream with no content must not
// create a message.
func TestStream_EmptyCloseSendsNothing(t *testing.T) {
	m, c := newMockBot(t)
	ctx := context.Background()
	s := c.SendMessageStream("user1")
	if err := s.Write(ctx, ""); err != nil {
		t.Fatalf("Write empty: %v", err)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(m.created) != 0 {
		t.Fatalf("created %d messages on an empty stream, want 0", len(m.created))
	}
}

// TestStream_SealsIntoNewMessages: when a segment reaches the cap the stream
// continues in a new message, and the concatenation of all segments equals the
// full input with no segment over the cap.
func TestStream_SealsIntoNewMessages(t *testing.T) {
	m, c := newMockBot(t)
	ctx := context.Background()
	s := c.SendMessageStreamInThread("user1", "root7")
	s.interval = 0
	s.segBytes = 20 // tiny cap so a short input seals several times

	// 95 chars with spaces so splitPoint has boundaries to prefer.
	input := strings.Repeat("ab cd ef ", 10) + "tail"
	if err := s.Write(ctx, input); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.created) < 2 {
		t.Fatalf("created %d messages, want >=2 (sealing)", len(m.created))
	}
	var sb strings.Builder
	for i := 1; i <= m.nextID; i++ {
		id := fmt.Sprintf("m%d", i)
		seg := m.latest[id]
		if len(seg) > s.segBytes {
			t.Fatalf("segment %s is %d bytes, over cap %d", id, len(seg), s.segBytes)
		}
		if m.threadOf[id] != "root7" {
			t.Fatalf("segment %s thread_root = %q, want root7", id, m.threadOf[id])
		}
		sb.WriteString(seg)
	}
	if sb.String() != input {
		t.Fatalf("reconstructed %q, want %q", sb.String(), input)
	}
}

// TestStream_InvalidUTF8MakesProgress pins that a chunk with no rune boundary in
// the whole window (a run of invalid-UTF-8 continuation bytes >= segBytes) does
// NOT spin forever under the mutex: splitPoint returns 0, and with nothing
// buffered the loop must force a hard cut. Guarded by a timeout so a regression
// fails fast instead of hanging the suite.
func TestStream_InvalidUTF8MakesProgress(t *testing.T) {
	m, c := newMockBot(t)
	ctx := context.Background()
	s := c.SendMessageStream("user1")
	s.interval = 0
	s.segBytes = 8

	// 20 continuation bytes (0x80): no UTF-8 rune starts anywhere.
	bad := make([]byte, 20)
	for i := range bad {
		bad[i] = 0x80
	}

	done := make(chan error, 1)
	go func() {
		if err := s.Write(ctx, string(bad)); err != nil {
			done <- err
			return
		}
		done <- s.Close(ctx)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Write/Close: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Write did not terminate (infinite loop under mutex) on invalid UTF-8")
	}

	// The liveness property is what matters: Write terminates and the forced
	// hard cut makes bounded progress (ceil(20/8) == 3 segments, not an unbounded
	// spin). Exact byte reconstruction is not asserted because JSON transport
	// replaces each invalid continuation byte with U+FFFD, so the received text
	// legitimately differs from the raw input.
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.nextID < 1 {
		t.Fatal("no message created from invalid-UTF-8 stream")
	}
	if m.nextID > 4 {
		t.Fatalf("created %d segments, want <=4 (bounded progress)", m.nextID)
	}
}

// TestStream_WriteAfterCloseErrors pins that a closed stream refuses writes.
func TestStream_WriteAfterCloseErrors(t *testing.T) {
	_, c := newMockBot(t)
	ctx := context.Background()
	s := c.SendMessageStream("user1")
	_ = s.Write(ctx, "hi")
	_ = s.Close(ctx)
	if err := s.Write(ctx, "more"); err == nil {
		t.Fatalf("Write after Close: want error, got nil")
	}
}

func TestSplitPoint(t *testing.T) {
	// Prefers the LAST space within the window (packs the segment as full as
	// possible): "hello world |foo", so the cut is after index 11.
	if got := splitPoint([]byte("hello world foo"), 12); got != 12 {
		t.Fatalf("splitPoint space = %d, want 12", got)
	}
	// Prefers a newline over a later space.
	if got := splitPoint([]byte("a\nb c d e f g"), 8); got != 2 {
		t.Fatalf("splitPoint newline = %d, want 2", got)
	}
	// Never splits a multibyte rune: 'é' is 2 bytes; max in the middle backs up.
	s := strings.Repeat("é", 5) // 10 bytes, no spaces
	if got := splitPoint([]byte(s), 5); got%2 != 0 {
		t.Fatalf("splitPoint rune = %d, want an even (rune-aligned) offset", got)
	}
}
