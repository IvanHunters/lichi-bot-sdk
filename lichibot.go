// Package lichibot is a minimal Go SDK for the Lichi Bot API (P1). A bot
// "connects and listens" by long-polling getUpdates; the Run loop hides that
// behind an onUpdate callback. Replies go through SendMessage. The transport is
// plain HTTPS to <baseURL>/bot/<token>/<method> (Telegram-method-compatible).
//
// Example (echo bot):
//
//	c := lichibot.New("https://lichi.chat", token)
//	c.Run(context.Background(), func(c *lichibot.Client, u lichibot.Update) {
//		if u.Message != nil && u.Message.Text != "" {
//			_ = c.SendMessage(u.Message.From, "echo: "+u.Message.Text)
//		}
//	})
package lichibot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Client talks to one bot's API endpoint.
type Client struct {
	baseURL string
	token   string
	http    *http.Client
	offset  int64 // highest update_id seen + 1 (long-poll cursor)
}

// New returns a client. baseURL is the server origin (e.g.
// "https://lichi.chat"); token is "<botUID>:<secret>" from @botfather.
func New(baseURL, token string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		http:    &http.Client{Timeout: 60 * time.Second},
	}
}

// Message is a Telegram-shaped incoming message (subset).
type Message struct {
	MsgID string `json:"msg_id"`
	From  string `json:"from"`
	To    string `json:"to"`
	Text  string `json:"text"`
	// Media carries attachments the user sent (photos, documents, video, voice,
	// round notes). Download the bytes with Client.Download(ctx, m.From, md.ID).
	Media []Media `json:"media,omitempty"`
	// Checklist is non-nil when the message is a shared checklist (a to-do list)
	// instead of plain text.
	Checklist *Checklist `json:"checklist,omitempty"`
	// ThreadRoot is the message id of the thread this message belongs to, set when
	// the user wrote inside a reply thread (or replied to a message). Echo it back
	// as the threadRoot argument of a Send*InThread method to answer in the same
	// thread without adding a reply bubble to the main chat. Empty for a top-level
	// message.
	ThreadRoot string `json:"thread_root,omitempty"`
}

// Media is one attachment on an incoming message. Use the kind helpers to branch.
type Media struct {
	ID          string `json:"id"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size,omitempty"`
	Filename    string `json:"filename,omitempty"`
	DurationMs  int    `json:"duration_ms,omitempty"`
	Circle      bool   `json:"circle,omitempty"` // a round video note
}

func (m Media) IsImage() bool { return strings.HasPrefix(m.ContentType, "image/") }
func (m Media) IsVideo() bool { return strings.HasPrefix(m.ContentType, "video/") }
func (m Media) IsVoice() bool { return strings.HasPrefix(m.ContentType, "audio/") }
func (m Media) IsFile() bool {
	return !m.IsImage() && !m.IsVideo() && !m.IsVoice()
}

// Checklist is a shared to-do list carried by a message.
type Checklist struct {
	Title string          `json:"title"`
	Items []ChecklistItem `json:"items"`
}

// ChecklistItem is one line of a checklist.
type ChecklistItem struct {
	ID      string `json:"id"`
	Text    string `json:"text"`
	Checked bool   `json:"checked"`
}

// InlineQuery is an inline_query update: the user typed "@bot <query>".
type InlineQuery struct {
	ID     string `json:"id"`
	From   string `json:"from"`
	Query  string `json:"query"`
	Offset string `json:"offset"`
}

// InlineResult is one item returned from AnswerInlineQuery. Type is one of
// article|photo|gif|video|document. For media results set URL (+ ThumbURL);
// for article/text set MessageText.
type InlineResult struct {
	Type        string `json:"type"`
	ID          string `json:"id"`
	Title       string `json:"title,omitempty"`
	ThumbURL    string `json:"thumb_url,omitempty"`
	URL         string `json:"url,omitempty"`
	MimeType    string `json:"mime_type,omitempty"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
	MessageText string `json:"message_text,omitempty"`
}

// InlineButton is one keyboard button: set URL (open a link) or CallbackData
// (tap back to the bot). Color is an optional client hint (our extension).
type InlineButton struct {
	Text         string `json:"text"`
	URL          string `json:"url,omitempty"`
	CallbackData string `json:"callback_data,omitempty"`
	Color        string `json:"color,omitempty"`
}

// InlineKeyboard is the reply_markup grid of buttons under a message.
type InlineKeyboard struct {
	Rows [][]InlineButton `json:"inline_keyboard"`
}

// CallbackQuery is a callback_query update: the user tapped a callback button.
type CallbackQuery struct {
	ID        string `json:"id"`
	From      string `json:"from"`
	MessageID string `json:"message_id"`
	Data      string `json:"data"`
}

// Update is one queue entry.
// CallEvent is a call_event update: the outcome of a call the bot placed with
// CallUser. Status is "answered", "rejected", or "ended"; for "ended", Reason is
// "completed" (the clip played out), "no_answer" (the ring timed out), or
// "hangup" (the user hung up).
type CallEvent struct {
	CallID string `json:"call_id"`
	UserID string `json:"user_id"`
	Status string `json:"status"`
	Reason string `json:"reason"`
}

type Update struct {
	UpdateID      int64          `json:"update_id"`
	Message       *Message       `json:"message"`
	InlineQuery   *InlineQuery   `json:"inline_query"`
	CallbackQuery *CallbackQuery `json:"callback_query"`
	CallEvent     *CallEvent     `json:"call_event"`
}

// User is the getMe result (subset).
type User struct {
	ID       string `json:"id"`
	IsBot    bool   `json:"is_bot"`
	Username string `json:"username"`
}

type apiEnvelope struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	Description string          `json:"description"`
	ErrorCode   int             `json:"error_code"`
}

// call POSTs a JSON request to one method and decodes result into out.
func (c *Client) call(ctx context.Context, method string, req, out any) error {
	var body []byte
	if req != nil {
		b, err := json.Marshal(req)
		if err != nil {
			return err
		}
		body = b
	}
	url := c.baseURL + "/bot/" + c.token + "/" + method
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var env apiEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return fmt.Errorf("lichibot: decode %s: %w", method, err)
	}
	if !env.OK {
		return fmt.Errorf("lichibot: %s: %s (code %d)", method, env.Description, env.ErrorCode)
	}
	if out != nil && len(env.Result) > 0 {
		return json.Unmarshal(env.Result, out)
	}
	return nil
}

// GetMe returns the bot's own identity.
func (c *Client) GetMe(ctx context.Context) (User, error) {
	var u User
	err := c.call(ctx, "getMe", nil, &u)
	return u, err
}

// SendMessage sends text to chatID (a user UID or "@username").
func (c *Client) SendMessage(ctx context.Context, chatID, text string) error {
	return c.call(ctx, "sendMessage", map[string]any{"chat_id": chatID, "text": text}, nil)
}

// SendMessageInThread posts text straight into the reply thread headed by
// threadRoot: the message joins that thread but is NOT shown as a reply bubble in
// the main chat and stays quiet in the chat list. Use the ThreadRoot of an
// incoming message to answer in its thread. threadRoot must be non-empty.
func (c *Client) SendMessageInThread(ctx context.Context, chatID, text, threadRoot string) error {
	return c.call(ctx, "sendMessage", map[string]any{"chat_id": chatID, "text": text, "thread_root": threadRoot}, nil)
}

// SendMessageInThreadMarkup is SendMessageInThread with an inline keyboard.
func (c *Client) SendMessageInThreadMarkup(ctx context.Context, chatID, text, threadRoot string, kb *InlineKeyboard) error {
	return c.call(ctx, "sendMessage", map[string]any{"chat_id": chatID, "text": text, "thread_root": threadRoot, "reply_markup": kb}, nil)
}

// SetCommands sets the bot's command list.
func (c *Client) SetCommands(ctx context.Context, cmds []map[string]string) error {
	return c.call(ctx, "setMyCommands", map[string]any{"commands": cmds}, nil)
}

// SendMessageMarkup sends text to chatID with an inline keyboard (buttons).
func (c *Client) SendMessageMarkup(ctx context.Context, chatID, text string, kb *InlineKeyboard) error {
	return c.call(ctx, "sendMessage", map[string]any{"chat_id": chatID, "text": text, "reply_markup": kb}, nil)
}

// EditMessageText rewrites a message's text (and buttons, when kb is non-nil).
func (c *Client) EditMessageText(ctx context.Context, chatID, messageID, text string, kb *InlineKeyboard) error {
	req := map[string]any{"chat_id": chatID, "message_id": messageID, "text": text}
	if kb != nil {
		req["reply_markup"] = kb
	}
	return c.call(ctx, "editMessageText", req, nil)
}

// EditMessageReplyMarkup replaces a message's inline keyboard (kb nil clears it).
func (c *Client) EditMessageReplyMarkup(ctx context.Context, chatID, messageID string, kb *InlineKeyboard) error {
	return c.call(ctx, "editMessageReplyMarkup", map[string]any{"chat_id": chatID, "message_id": messageID, "reply_markup": kb}, nil)
}

// sendResult captures the created message id so a stream can rewrite it.
type sendResult struct {
	MessageID string `json:"message_id"`
}

// sendReturningID sends text (optionally straight into a thread) and returns the
// new message id, so a MessageStream can edit it in place.
func (c *Client) sendReturningID(ctx context.Context, chatID, text, threadRoot string) (string, error) {
	req := map[string]any{"chat_id": chatID, "text": text}
	if threadRoot != "" {
		req["thread_root"] = threadRoot
	}
	var res sendResult
	if err := c.call(ctx, "sendMessage", req, &res); err != nil {
		return "", err
	}
	return res.MessageID, nil
}

// Stream tuning. A message is rewritten in place at most once per
// StreamEditInterval while chunks arrive, and sealed into a NEW message once it
// reaches StreamSegmentBytes (just under the server's bot text cap), so a long
// reply flows across however many messages it needs.
const (
	StreamEditInterval = 450 * time.Millisecond
	StreamSegmentBytes = 30000
)

// MessageStream builds a bot message progressively: the bot writes chunks as it
// produces them (a token at a time from an LLM, lines of a log) and the SDK keeps
// the on-screen message in sync, throttling edits so one answer is a single
// growing bubble instead of a burst of messages. When a segment reaches the text
// cap the stream seals it and continues in a new message. Create one with
// Client.SendMessageStream / SendMessageStreamInThread, write with Write, and
// always Close when done. A MessageStream is NOT safe for concurrent use; drive
// it from one goroutine.
type MessageStream struct {
	c          *Client
	chatID     string
	threadRoot string
	segBytes   int
	interval   time.Duration

	mu       sync.Mutex
	curMsgID string
	curText  []byte // text of the current (unsealed) message segment
	dirty    bool   // curText changed since the last commit
	lastEdit time.Time
	closed   bool
}

// SendMessageStream starts a streaming message to chatID. Nothing is sent until
// the first non-empty Write.
func (c *Client) SendMessageStream(chatID string) *MessageStream {
	return c.newStream(chatID, "")
}

// SendMessageStreamInThread starts a streaming message straight into the reply
// thread headed by threadRoot (quiet in the chat list, shown inside the thread).
func (c *Client) SendMessageStreamInThread(chatID, threadRoot string) *MessageStream {
	return c.newStream(chatID, threadRoot)
}

func (c *Client) newStream(chatID, threadRoot string) *MessageStream {
	return &MessageStream{
		c: c, chatID: chatID, threadRoot: threadRoot,
		segBytes: StreamSegmentBytes, interval: StreamEditInterval,
	}
}

// Write appends text to the stream. The on-screen message is created on the first
// non-empty Write and updated (throttled) as more text arrives; a segment that
// reaches the text cap is sealed and the stream continues in a new message. Write
// after Close returns an error.
//
// On a non-nil error the chunk may be only partially sent (a sealed segment can
// commit while the remainder fails), so the stream is left in an undefined state:
// callers must stop writing and Close it rather than retrying the same chunk.
func (s *MessageStream) Write(ctx context.Context, chunk string) error {
	if chunk == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return fmt.Errorf("lichibot: write to a closed stream")
	}
	b := []byte(chunk)
	for len(s.curText)+len(b) > s.segBytes {
		space := s.segBytes - len(s.curText)
		cut := splitPoint(b, space)
		if cut == 0 {
			// splitPoint found no rune boundary at or before `space`. If text is
			// already buffered, seal it: the next iteration gets a full segment of
			// room and makes progress. If nothing is buffered, there is nothing to
			// seal, so force a hard byte cut instead. This happens only for input
			// with no rune boundary in the whole window (a run of invalid-UTF-8
			// continuation bytes); without the forced cut the loop would spin
			// forever holding s.mu. space == segBytes here (curText is empty) and
			// 0 < space < len(b), so the cut is in range and advances b.
			if len(s.curText) > 0 {
				if err := s.commitLocked(ctx, true); err != nil {
					return err
				}
				s.curMsgID = ""
				s.curText = s.curText[:0]
				continue
			}
			cut = space
		}
		s.curText = append(s.curText, b[:cut]...)
		if err := s.commitLocked(ctx, true); err != nil { // seal the full segment
			return err
		}
		s.curMsgID = ""
		s.curText = s.curText[:0]
		b = b[cut:]
	}
	s.curText = append(s.curText, b...)
	s.dirty = true
	// Create the bubble immediately on first content so the reader sees it appear;
	// throttle the subsequent in-place edits.
	if s.curMsgID == "" {
		return s.commitLocked(ctx, true)
	}
	if time.Since(s.lastEdit) >= s.interval {
		return s.commitLocked(ctx, false)
	}
	return nil
}

// Flush pushes the current text to the server immediately, bypassing the edit
// throttle.
func (s *MessageStream) Flush(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	return s.commitLocked(ctx, true)
}

// Close flushes any pending text and finalizes the stream. Closing a stream that
// never received content sends nothing. After Close, Write returns an error.
func (s *MessageStream) Close(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	err := s.commitLocked(ctx, true)
	s.closed = true
	return err
}

// MessageID returns the id of the current (latest) message segment, or "" if no
// content has been sent yet. After Close, use it to attach buttons via
// EditMessageReplyMarkup.
func (s *MessageStream) MessageID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.curMsgID
}

// commitLocked creates the current segment's message (first time) or edits it to
// curText. With force=false it edits only when the throttle interval has elapsed.
// Caller holds s.mu.
func (s *MessageStream) commitLocked(ctx context.Context, force bool) error {
	if s.curMsgID != "" && !s.dirty {
		return nil
	}
	if len(s.curText) == 0 {
		return nil
	}
	if s.curMsgID == "" {
		id, err := s.c.sendReturningID(ctx, s.chatID, string(s.curText), s.threadRoot)
		if err != nil {
			return err
		}
		s.curMsgID = id
		s.dirty = false
		s.lastEdit = time.Now()
		return nil
	}
	if !force && time.Since(s.lastEdit) < s.interval {
		return nil
	}
	if err := s.c.EditMessageText(ctx, s.chatID, s.curMsgID, string(s.curText), nil); err != nil {
		return err
	}
	s.dirty = false
	s.lastEdit = time.Now()
	return nil
}

// splitPoint returns how many bytes of b to take so the cut lands on a rune
// boundary at or before max, preferring the last newline or space in the final
// stretch so a segment does not split mid-word. It returns 0 when max <= 0 and
// also when no rune boundary exists at or before max (a window of >=max invalid
// UTF-8 continuation bytes); callers must force progress in that case.
func splitPoint(b []byte, max int) int {
	if max <= 0 {
		return 0
	}
	if max >= len(b) {
		return len(b)
	}
	// Back max down to a rune boundary.
	cut := max
	for cut > 0 && !utf8.RuneStart(b[cut]) {
		cut--
	}
	// Prefer a newline, then a space, within the last 400 bytes of the window.
	lo := cut - 400
	if lo < 0 {
		lo = 0
	}
	for i := cut - 1; i >= lo; i-- {
		if b[i] == '\n' {
			return i + 1
		}
	}
	for i := cut - 1; i >= lo; i-- {
		if b[i] == ' ' {
			return i + 1
		}
	}
	return cut
}

// AnswerCallback answers a callback_query (from Update.CallbackQuery) with an
// optional toast; showAlert makes the client show a modal instead of a toast.
func (c *Client) AnswerCallback(ctx context.Context, callbackQueryID, text string, showAlert bool) error {
	return c.call(ctx, "answerCallbackQuery", map[string]any{
		"callback_query_id": callbackQueryID,
		"text":              text,
		"show_alert":        showAlert,
	}, nil)
}

// SendPhoto uploads an image to chatID with an optional caption. contentType
// must be image/* (e.g. "image/png"). filename is for the upload part only.
func (c *Client) SendPhoto(ctx context.Context, chatID, filename, contentType string, data []byte, caption string) error {
	return c.sendMedia(ctx, "sendPhoto", chatID, filename, contentType, data, caption, nil)
}

// SendDocument uploads an arbitrary file to chatID with an optional caption.
// The original filename is preserved on the file bubble.
func (c *Client) SendDocument(ctx context.Context, chatID, filename, contentType string, data []byte, caption string) error {
	return c.sendMedia(ctx, "sendDocument", chatID, filename, contentType, data, caption, nil)
}

// SendVideo uploads a video (video/*) to chatID with an optional caption, shown
// as an inline video bubble.
func (c *Client) SendVideo(ctx context.Context, chatID, filename, contentType string, data []byte, caption string) error {
	return c.sendMedia(ctx, "sendVideo", chatID, filename, contentType, data, caption, nil)
}

// SendVoice uploads a voice note (audio/*) to chatID. durationMs > 0 makes the
// client render the waveform voice bubble rather than a plain file.
func (c *Client) SendVoice(ctx context.Context, chatID, filename, contentType string, data []byte, caption string, durationMs int) error {
	return c.sendMedia(ctx, "sendVoice", chatID, filename, contentType, data, caption,
		map[string]string{"duration": strconv.Itoa(durationMs)})
}

// SendPhotoInThread uploads an image straight into the reply thread headed by
// threadRoot (quiet in the main chat; shown inside the thread). threadRoot must
// be non-empty.
func (c *Client) SendPhotoInThread(ctx context.Context, chatID, filename, contentType string, data []byte, caption, threadRoot string) error {
	return c.sendMedia(ctx, "sendPhoto", chatID, filename, contentType, data, caption,
		map[string]string{"thread_root": threadRoot})
}

// SendVideoInThread uploads a video straight into the thread headed by threadRoot.
func (c *Client) SendVideoInThread(ctx context.Context, chatID, filename, contentType string, data []byte, caption, threadRoot string) error {
	return c.sendMedia(ctx, "sendVideo", chatID, filename, contentType, data, caption,
		map[string]string{"thread_root": threadRoot})
}

// SendDocumentInThread uploads a file straight into the thread headed by threadRoot.
func (c *Client) SendDocumentInThread(ctx context.Context, chatID, filename, contentType string, data []byte, caption, threadRoot string) error {
	return c.sendMedia(ctx, "sendDocument", chatID, filename, contentType, data, caption,
		map[string]string{"thread_root": threadRoot})
}

// CallUser places a voice call to chatID that plays the given audio clip once
// the user answers, then hangs up. audio may be any common format (mp3, m4a,
// wav, ogg/opus) — the server transcodes it; an undecodable file returns a 400.
// It returns the new call_id. The direction gate applies: the user must have
// written to the bot first, else this fails with a 403. The call's outcome
// arrives on GetUpdates as an Update with a CallEvent (answered / rejected /
// ended).
func (c *Client) CallUser(ctx context.Context, chatID string, audio []byte) (string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("chat_id", chatID); err != nil {
		return "", err
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="voice"; filename="clip.ogg"`)
	h.Set("Content-Type", "audio/ogg")
	part, err := mw.CreatePart(h)
	if err != nil {
		return "", err
	}
	if _, err := part.Write(audio); err != nil {
		return "", err
	}
	if err := mw.Close(); err != nil {
		return "", err
	}
	url := c.baseURL + "/bot/" + c.token + "/callUser"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, &buf)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var env apiEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return "", fmt.Errorf("lichibot: decode callUser: %w", err)
	}
	if !env.OK {
		return "", fmt.Errorf("lichibot: callUser: %s (code %d)", env.Description, env.ErrorCode)
	}
	var out struct {
		CallID string `json:"call_id"`
	}
	if err := json.Unmarshal(env.Result, &out); err != nil {
		return "", fmt.Errorf("lichibot: callUser result: %w", err)
	}
	return out.CallID, nil
}

// Download fetches the bytes of a received attachment. owner is the media owner
// (use the incoming Message.From), id is Media.ID. Authenticated by the bot
// token — the bot may download anything a user sent it (and its own uploads).
func (c *Client) Download(ctx context.Context, owner, id string) ([]byte, error) {
	url := c.baseURL + "/bot/" + c.token + "/file/" + owner + "/" + id
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("lichibot: download %s/%s: status %d", owner, id, resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

// SendChecklist sends a shared to-do list (title + items) to chatID. Items are
// created unchecked; either party can tick them.
func (c *Client) SendChecklist(ctx context.Context, chatID, title string, items []string) error {
	return c.call(ctx, "sendChecklist",
		map[string]any{"chat_id": chatID, "title": title, "items": items}, nil)
}

// MediaUpload is one file for SendMediaGroup.
type MediaUpload struct {
	Filename    string
	ContentType string
	Data        []byte
}

// SendMediaGroup sends several files as one album message with an optional
// caption (max 10 files — extras are ignored by the server).
func (c *Client) SendMediaGroup(ctx context.Context, chatID, caption string, files []MediaUpload) error {
	return c.sendMediaGroup(ctx, chatID, caption, "", files)
}

// SendMediaGroupInThread sends an album straight into the reply thread headed by
// threadRoot (quiet in the main chat; shown inside the thread). threadRoot must
// be non-empty.
func (c *Client) SendMediaGroupInThread(ctx context.Context, chatID, caption, threadRoot string, files []MediaUpload) error {
	return c.sendMediaGroup(ctx, chatID, caption, threadRoot, files)
}

func (c *Client) sendMediaGroup(ctx context.Context, chatID, caption, threadRoot string, files []MediaUpload) error {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("chat_id", chatID); err != nil {
		return err
	}
	if caption != "" {
		if err := mw.WriteField("caption", caption); err != nil {
			return err
		}
	}
	if threadRoot != "" {
		if err := mw.WriteField("thread_root", threadRoot); err != nil {
			return err
		}
	}
	for i, f := range files {
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition",
			fmt.Sprintf(`form-data; name="file%d"; filename=%q`, i, f.Filename))
		if f.ContentType != "" {
			h.Set("Content-Type", f.ContentType)
		}
		part, err := mw.CreatePart(h)
		if err != nil {
			return err
		}
		if _, err := part.Write(f.Data); err != nil {
			return err
		}
	}
	if err := mw.Close(); err != nil {
		return err
	}
	url := c.baseURL + "/bot/" + c.token + "/sendMediaGroup"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var env apiEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return fmt.Errorf("lichibot: decode sendMediaGroup: %w", err)
	}
	if !env.OK {
		return fmt.Errorf("lichibot: sendMediaGroup: %s (code %d)", env.Description, env.ErrorCode)
	}
	return nil
}

// sendMedia posts a multipart request (chat_id + caption + optional extra
// fields + one file part) to a media method.
func (c *Client) sendMedia(ctx context.Context, method, chatID, filename, contentType string, data []byte, caption string, extra map[string]string) error {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("chat_id", chatID); err != nil {
		return err
	}
	if caption != "" {
		if err := mw.WriteField("caption", caption); err != nil {
			return err
		}
	}
	for k, v := range extra {
		if err := mw.WriteField(k, v); err != nil {
			return err
		}
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, filename))
	if contentType != "" {
		h.Set("Content-Type", contentType)
	}
	part, err := mw.CreatePart(h)
	if err != nil {
		return err
	}
	if _, err := part.Write(data); err != nil {
		return err
	}
	if err := mw.Close(); err != nil {
		return err
	}
	url := c.baseURL + "/bot/" + c.token + "/" + method
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var env apiEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return fmt.Errorf("lichibot: decode %s: %w", method, err)
	}
	if !env.OK {
		return fmt.Errorf("lichibot: %s: %s (code %d)", method, env.Description, env.ErrorCode)
	}
	return nil
}

// AnswerInlineQuery answers an inline_query (from Update.InlineQuery) with a
// list of results the client will show in its inline panel.
func (c *Client) AnswerInlineQuery(ctx context.Context, inlineQueryID string, results []InlineResult) error {
	return c.call(ctx, "answerInlineQuery", map[string]any{
		"inline_query_id": inlineQueryID,
		"results":         results,
	}, nil)
}

// GetUpdates long-polls for new updates (timeout seconds) and advances the
// internal cursor so each update is returned once.
func (c *Client) GetUpdates(ctx context.Context, timeout int) ([]Update, error) {
	var ups []Update
	err := c.call(ctx, "getUpdates", map[string]any{
		"offset":  c.offset,
		"timeout": timeout,
	}, &ups)
	if err != nil {
		return nil, err
	}
	for _, u := range ups {
		if u.UpdateID >= c.offset {
			c.offset = u.UpdateID + 1
		}
	}
	return ups, nil
}

// Run is the long-poll loop: it calls onUpdate for each update until ctx is
// cancelled. Transient errors back off and retry.
func (c *Client) Run(ctx context.Context, onUpdate func(*Client, Update)) error {
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		ups, err := c.GetUpdates(ctx, 25)
		if err != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Second):
			}
			continue
		}
		for _, u := range ups {
			onUpdate(c, u)
		}
	}
}
