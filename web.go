package main

// `gmsg web`: a small local web client for the paired phone (an unofficial alternative to messages.google.com/web).
// Read conversations and threads, receive live messages, and send. There is no confirmation prompt:
// the compose box's Send button is the confirmation, so the server is locked down instead:
//   - it only listens on a loopback address and refuses any Host header that is not that address (DNS rebinding);
//   - every /api request needs a random per-run token (sent as a header, shown once in the URL fragment);
//   - POSTs also need a same-origin Origin header and a JSON content type, so another web page can't send as you;
//   - sends are rate limited and size capped; message text is never logged.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

//go:embed web/index.html web/app.js web/app.css web/theme.js web/favicon.png web/favicon-unread.png
var webFS embed.FS

const (
	webDefaultAddr       = "127.0.0.1:8765"
	webMaxRecipients     = 20
	webMsgLoadsPerMinute = 240
	webMaxMessages       = 1000 // most messages one thread request may ask for (read from the phone 50 at a time)
	webMaxBodyBytes      = 16 << 10
	webMaxTextRunes      = 4000
	webSendsPerMinute    = 20
	webReactsPerMinute   = 60
	webMaxEmojiBytes     = 32
	webRequestTimeout    = 60 * time.Second
	webHeartbeat         = 20 * time.Second
)

var (
	convIDRe = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
	numberRe = regexp.MustCompile(`^\+?[0-9]{3,20}$`)
	msgIDRe  = regexp.MustCompile(`^[A-Za-z0-9_.:=+/-]{1,160}$`)
)

// ---- views ---------------------------------------------------------------------------------------------------

type convView struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Preview string `json:"preview"`
	Unread  bool   `json:"unread"`
	LastMs  int64  `json:"last_ms"`
	Type    string `json:"type"`
	Group   bool   `json:"group,omitempty"`
	// Avatar is the participant ID whose contact photo may be fetched from /api/avatar (1:1 chats only).
	Avatar string `json:"avatar,omitempty"`
	// Number is the other person's number in a 1:1 chat, so "Start chat" can open the existing conversation.
	Number string `json:"number,omitempty"`
	// Members are the other participants of a group chat (first four), for the stacked avatar in the list.
	Members []memberView `json:"members,omitempty"`
	// React is set when the latest message in the thread is somebody's text-style reaction ("Loved “…”"): the emoji.
	React string `json:"react,omitempty"`
}

type memberView struct {
	Name   string `json:"name"`
	Avatar string `json:"avatar,omitempty"` // participant id for /api/avatar
}

type msgView struct {
	ID             string `json:"id"`
	ConversationID string `json:"conversation_id"`
	Dir            string `json:"dir"` // "in" or "out"
	Sender         string `json:"sender"`
	// SenderID is the sender's participant id (incoming only), for their photo in group threads.
	SenderID string `json:"sender_id,omitempty"`
	Text     string `json:"text"`
	TimeMs   int64  `json:"time_ms"`
	Status   string `json:"status"`
	// Reactions are placed on the message they belong to (native ones from the phone, plus SMS-style text
	// reactions folded in by foldTapbacks). Tapback marks a message whose text is itself a reaction.
	Reactions []reactionView `json:"reactions,omitempty"`
	Tapback   bool           `json:"tapback,omitempty"`
	System    bool           `json:"system,omitempty"`   // a notice from the phone ("RCS chat with …", someone joined): shown as a centred notice
	Reply     bool           `json:"reply,omitempty"`    // a reply: an iPhone's ("Replied to a message:" removed from Text) or a native RCS one
	ReplyTo   string         `json:"reply_to,omitempty"` // a native RCS reply names the message it answers; an iPhone's does not
	Media     []mediaView    `json:"media,omitempty"`
	// Link is the preview Google Messages itself made for a link in this message (no fetching on our side).
	Link    *previewView `json:"link,omitempty"`
	linkImg string       // the preview's image URL; only fetched (through the guarded proxy) with --auto-previews
}

type reactionView struct {
	Emoji string `json:"emoji"`
	Count int    `json:"count"`
	Mine  bool   `json:"mine"`
	// By lists who reacted ("You" for this user), shown on hover.
	By []string `json:"by,omitempty"`
	// Text marks a reaction that was folded in from SMS-style reaction messages (not a native one), so a live update that
	// lacks it does not erase it.
	Text bool `json:"text,omitempty"`
}

// backend is everything the web server needs from the phone; tests use a fake.
type backend interface {
	Conversations(ctx context.Context, n int) ([]convView, error)
	// Messages returns up to n of the newest messages of a conversation, and whether older ones exist.
	Messages(ctx context.Context, convID string, n int) (msgs []msgView, more bool, err error)
	SendToConversation(ctx context.Context, convID, text string) error
	SendToNumber(ctx context.Context, number, text string) (convID string, err error)
	// SendMedia sends the files (the caption, if any, goes with the first) to a conversation or a number; exactly one of
	// convID and number is set. It returns the conversation id.
	// It also returns how many files went out, so a failure part way can be reported without inviting a duplicate resend.
	SendMedia(ctx context.Context, convID, number, text string, files []uploadFile) (convID2 string, sent int, err error)
	// SendReaction adds, removes or switches this user's reaction on a message. action is "add", "remove" or "switch".
	SendReaction(ctx context.Context, convID, messageID, emoji, action string) error
	// Media streams attachment idx of a message the page has loaded (or its small preview with thumb); errNoMedia if unknown.
	Media(ctx context.Context, messageID string, idx int, thumb bool) (*mediaStream, error)
	// RequestFull asks the phone for the full-size version of an attachment that only has a preview so far.
	// It returns the updated message when the phone answered with one.
	RequestFull(ctx context.Context, messageID string, idx int) (*msgView, error)
	// Contacts returns the phone's top contacts and all contacts (cached by the real backend).
	Contacts(ctx context.Context) (contactsView, error)
	// Avatar returns the contact photo for a participant, or (nil, nil) when they have none.
	Avatar(ctx context.Context, participantID string) ([]byte, error)
}

func msgFromMessage(m *gmproto.Message) msgView { return msgFromMessageIn(m, nil) }

// msgFromMessageIn is msgFromMessage with the conversation's participants, so reactions know who is "you".
func msgFromMessageIn(m *gmproto.Message, pp people) msgView {
	v := msgView{
		ID:             m.GetMessageID(),
		ConversationID: m.GetConversationID(),
		Dir:            "out",
		Text:           messageText(m),
		TimeMs:         messageTime(m.GetTimestamp()).UnixMilli(),
		Status:         m.GetMessageStatus().GetStatus().String(),
	}
	if v.TimeMs < 0 {
		v.TimeMs = 0
	}
	v.Reactions = reactionsFromMessage(m, pp)
	v.Media = mediaViewsOf(m)
	if lp := m.GetLinkPreview(); lp.GetURL() != "" && (lp.GetTitle() != "" || lp.GetDescription() != "") {
		if u, err := url.Parse(lp.GetURL()); err == nil && checkPreviewURL(u) == nil {
			v.Link = &previewView{URL: lp.GetURL(), Title: clip(lp.GetTitle(), 160), Desc: clip(lp.GetDescription(), 300), Site: clip(u.Hostname(), 80)}
			if iu, err := url.Parse(lp.GetImageURL()); err == nil && lp.GetImageURL() != "" && checkPreviewURL(iu) == nil {
				v.linkImg, v.Link.Image = lp.GetImageURL(), true
			}
		}
	}
	if body, ok := stripReplyHeader(v.Text); ok { // iPhones wrap a reply as "Replied to a message:" + its own text
		v.Text, v.Reply = body, true
	}
	if id := m.GetReplyMessage().GetMessageID(); id != "" && id != v.ID {
		v.Reply, v.ReplyTo = true, id
	}
	v.System = strings.HasPrefix(v.Status, "TOMBSTONE_")
	if v.System {
		v.Reactions = nil
	}
	_, v.Tapback = parseTapback(v.Text)
	v.Tapback = v.Tapback && !v.System
	if isIncoming(m) {
		v.Dir = "in"
		if p := m.GetSenderParticipant(); p != nil {
			v.SenderID = p.GetID().GetParticipantID()
			v.Sender = p.GetFullName()
			if v.Sender == "" {
				v.Sender = p.GetID().GetNumber()
			}
			if v.Sender == "" {
				v.Sender = p.GetFormattedNumber()
			}
		}
	} else {
		v.Sender = "me"
	}
	return v
}

// ---- event hub -----------------------------------------------------------------------------------------------

type hub struct {
	mu   sync.Mutex
	subs map[chan any]struct{}
}

func newHub() *hub { return &hub{subs: map[chan any]struct{}{}} }

func (h *hub) subscribe() (chan any, func()) {
	ch := make(chan any, 64)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
}

func (h *hub) publish(m msgView) { h.publishAny(m) }

func (h *hub) publishTyping(t typingView) { h.publishAny(t) }

func (h *hub) publishAny(m any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- m:
		default: // slow subscriber: drop rather than block the phone event loop
		}
	}
}

// ---- server --------------------------------------------------------------------------------------------------

type webServer struct {
	be    backend
	token string
	hosts map[string]bool
	hub   *hub
	now   func() time.Time

	mu          sync.Mutex
	sends       []time.Time
	reacts      []time.Time
	uploads     []time.Time
	uploadTries []time.Time
	gifReqs     []time.Time
	upSem       chan struct{} // concurrent uploads
	gifSem      chan struct{} // concurrent picture fetches
	msgLoads    []time.Time
	gif         *gifClient
	avatars     map[string]avatarEntry
	avSem       chan struct{}

	previews     []time.Time
	fulls        []time.Time
	mediaSem     chan struct{}
	pv           *previewer
	autoPreviews bool
}

const (
	webPreviewsPerMinute = 30
	webFullsPerMinute    = 40
)

type avatarEntry struct {
	data []byte // nil: the phone has no photo for this participant
	ctyp string
	at   time.Time
}

const (
	avatarMaxBytes = 256 << 10 // a contact photo larger than this is not served (500 cached photos stay under 128 MB)
	avatarHitTTL   = 6 * time.Hour
	avatarMissTTL  = 10 * time.Minute
	avatarMaxKeep  = 500
)

var avatarIDRe = regexp.MustCompile(`^[A-Za-z0-9_.:=+-]{1,128}$`)

func newWebServer(be backend, token string, hosts []string) *webServer {
	h := map[string]bool{}
	for _, x := range hosts {
		h[strings.ToLower(x)] = true
	}
	return &webServer{be: be, token: token, hosts: h, hub: newHub(), now: time.Now,
		avatars: map[string]avatarEntry{}, avSem: make(chan struct{}, 3),
		mediaSem: make(chan struct{}, 4), pv: newPreviewer(), gif: newGifClient(), upSem: make(chan struct{}, 2), gifSem: make(chan struct{}, 4)}
}

func newToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err) // no entropy: refuse to run rather than use a guessable token
	}
	return hex.EncodeToString(b)
}

func (s *webServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.static("web/index.html", "text/html; charset=utf-8"))
	mux.HandleFunc("GET /app.js", s.static("web/app.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /app.css", s.static("web/app.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /theme.js", s.static("web/theme.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /favicon.png", s.static("web/favicon.png", "image/png"))
	mux.HandleFunc("GET /favicon-unread.png", s.static("web/favicon-unread.png", "image/png"))
	mux.HandleFunc("GET /api/conversations", s.api(s.handleConversations))
	mux.HandleFunc("GET /api/messages", s.api(s.handleMessages))
	mux.HandleFunc("GET /api/avatar", s.api(s.handleAvatar))
	mux.HandleFunc("GET /api/media", s.api(s.handleMedia))
	mux.HandleFunc("GET /api/preview", s.api(s.handlePreview))
	mux.HandleFunc("GET /api/preview/image", s.api(s.handlePreviewImage))
	mux.HandleFunc("GET /api/config", s.api(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"auto_previews": s.autoPreviews})
	}))
	mux.HandleFunc("GET /api/events", s.api(s.handleEvents))
	mux.HandleFunc("POST /api/send", s.api(s.handleSend))
	mux.HandleFunc("POST /api/send-media", s.apiMultipart(s.handleSendMedia))
	mux.HandleFunc("GET /api/contacts", s.api(s.handleContacts))
	mux.HandleFunc("GET /api/gifs", s.api(s.handleGifs))
	mux.HandleFunc("GET /api/gifimg", s.api(s.handleGifImg))
	mux.HandleFunc("POST /api/react", s.api(s.handleReact))
	mux.HandleFunc("POST /api/fullsize", s.api(s.handleFullSize))
	return s.guard(mux)
}

// guard rejects wrong Host headers (DNS rebinding) and sets restrictive headers on everything.
func (s *webServer) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.hosts[strings.ToLower(r.Host)] {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' blob:; media-src 'self' blob:; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

// api checks the token on every call, plus Origin and content type on POST.
func (s *webServer) api(next http.HandlerFunc) http.HandlerFunc {
	return s.apiWith("application/json", next)
}

// apiWith checks the token and, for POSTs, the same-origin Origin header and the required content type.
func (s *webServer) apiWith(contentType string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("X-Gmsg-Token")
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
			writeErr(w, http.StatusUnauthorized, "missing or wrong token")
			return
		}
		if r.Method == http.MethodPost {
			if r.Header.Get("Origin") != "http://"+r.Host {
				writeErr(w, http.StatusForbidden, "bad origin")
				return
			}
			if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, contentType) {
				writeErr(w, http.StatusUnsupportedMediaType, "content type must be "+contentType)
				return
			}
		}
		next(w, r)
	}
}

func (s *webServer) static(name, ctype string) http.HandlerFunc {
	data, err := webFS.ReadFile(name)
	if err != nil {
		panic(err)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", ctype)
		_, _ = w.Write(data)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func queryInt(r *http.Request, key string, def, max int) int {
	n := def
	if v := r.URL.Query().Get(key); v != "" {
		fmt.Sscan(v, &n)
	}
	if n < 1 {
		n = def
	}
	if n > max {
		n = max
	}
	return n
}

func (s *webServer) handleConversations(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), webRequestTimeout)
	defer cancel()
	cs, err := s.be.Conversations(ctx, queryInt(r, "n", 30, 100))
	if err != nil {
		logWebErr("conversations", err)
		writeErr(w, http.StatusBadGateway, "could not load conversations from the phone")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"conversations": cs})
}

// handleAvatar serves a contact photo. Misses are cached too, so a contact without a photo costs one phone request.
func (s *webServer) handleAvatar(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("p")
	if !avatarIDRe.MatchString(id) {
		writeErr(w, http.StatusBadRequest, "bad participant id")
		return
	}
	e, ok := s.cachedAvatar(id)
	if !ok {
		select {
		case s.avSem <- struct{}{}:
			defer func() { <-s.avSem }()
		case <-r.Context().Done():
			return
		}
		if e, ok = s.cachedAvatar(id); !ok { // another request may have filled it while we waited
			ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
			defer cancel()
			data, err := s.be.Avatar(ctx, id)
			if err != nil {
				logWebErr("avatar", err)
				writeErr(w, http.StatusBadGateway, "could not load the photo from the phone")
				return
			}
			e = avatarEntry{at: s.now()}
			if len(data) > 0 && len(data) <= avatarMaxBytes {
				switch ct := http.DetectContentType(data); ct {
				case "image/jpeg", "image/png", "image/gif", "image/webp":
					e.data, e.ctyp = data, ct
				}
			}
			s.mu.Lock()
			if len(s.avatars) >= avatarMaxKeep {
				s.avatars = map[string]avatarEntry{}
			}
			s.avatars[id] = e
			s.mu.Unlock()
		}
	}
	if e.data == nil {
		writeErr(w, http.StatusNotFound, "no photo")
		return
	}
	w.Header().Set("Content-Type", e.ctyp)
	_, _ = w.Write(e.data)
}

func (s *webServer) cachedAvatar(id string) (avatarEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.avatars[id]
	if !ok {
		return e, false
	}
	ttl := avatarHitTTL
	if e.data == nil {
		ttl = avatarMissTTL
	}
	if s.now().Sub(e.at) > ttl {
		delete(s.avatars, id)
		return avatarEntry{}, false
	}
	return e, true
}

func (s *webServer) handleMessages(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("c")
	if !convIDRe.MatchString(id) {
		writeErr(w, http.StatusBadRequest, "bad conversation id")
		return
	}
	if !s.allow(&s.msgLoads, webMsgLoadsPerMinute) { // each load is several requests to the phone
		writeErr(w, http.StatusTooManyRequests, "too many history loads, wait a minute")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), webRequestTimeout)
	defer cancel()
	ms, more, err := s.be.Messages(ctx, id, queryInt(r, "n", 50, webMaxMessages))
	if err != nil {
		logWebErr("messages", err)
		writeErr(w, http.StatusBadGateway, "could not load messages from the phone")
		return
	}
	sort.SliceStable(ms, func(i, j int) bool { return ms[i].TimeMs < ms[j].TimeMs })
	s.registerLinks(ms)
	ms = foldTapbacks(ms)
	writeJSON(w, http.StatusOK, map[string]any{"messages": ms, "more": more})
}

// allow is a sliding one-minute window limiter over *list.
func (s *webServer) allow(list *[]time.Time, limit int) bool { return s.allowN(list, limit, 1) }

// roomFor reports whether one more event would be allowed, without recording it.
func (s *webServer) roomFor(list *[]time.Time, limit int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	cut, n := s.now().Add(-time.Minute), 0
	for _, t := range *list {
		if t.After(cut) {
			n++
		}
	}
	return n < limit
}

// allowTwo records one event on a and n events on b only if both fit (all or none), so a refusal by one limiter never spends
// the other's budget.
func (s *webServer) allowTwo(a *[]time.Time, limA int, b *[]time.Time, limB, n int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	cut := s.now().Add(-time.Minute)
	prune := func(list *[]time.Time) {
		keep := (*list)[:0]
		for _, t := range *list {
			if t.After(cut) {
				keep = append(keep, t)
			}
		}
		*list = keep
	}
	prune(a)
	prune(b)
	if len(*a)+1 > limA || len(*b)+n > limB {
		return false
	}
	now := s.now()
	*a = append(*a, now)
	for i := 0; i < n; i++ {
		*b = append(*b, now)
	}
	return true
}

// allowN is allow for n events at once (all or none).
func (s *webServer) allowN(list *[]time.Time, limit, n int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	cut := s.now().Add(-time.Minute)
	keep := (*list)[:0]
	for _, t := range *list {
		if t.After(cut) {
			keep = append(keep, t)
		}
	}
	*list = keep
	if len(*list)+n > limit {
		return false
	}
	for i := 0; i < n; i++ {
		*list = append(*list, s.now())
	}
	return true
}

func (s *webServer) allowSend() bool  { return s.allow(&s.sends, webSendsPerMinute) }
func (s *webServer) allowReact() bool { return s.allow(&s.reacts, webReactsPerMinute) }

type sendReq struct {
	ConversationID string `json:"conversation_id"`
	Number         string `json:"number"`
	Text           string `json:"text"`
}

func (s *webServer) handleSend(w http.ResponseWriter, r *http.Request) {
	var req sendReq
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, webMaxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request body")
		return
	}
	text := strings.TrimSpace(req.Text)
	switch {
	case text == "":
		writeErr(w, http.StatusBadRequest, "empty message")
		return
	case !utf8.ValidString(text) || utf8.RuneCountInString(text) > webMaxTextRunes:
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("message must be valid text of at most %d characters", webMaxTextRunes))
		return
	case (req.ConversationID == "") == (req.Number == ""):
		writeErr(w, http.StatusBadRequest, "give exactly one of conversation_id or number")
		return
	case req.ConversationID != "" && !convIDRe.MatchString(req.ConversationID):
		writeErr(w, http.StatusBadRequest, "bad conversation id")
		return
	case req.Number != "" && len(splitNumbers(req.Number)) == 0:
		writeErr(w, http.StatusBadRequest, "bad phone number (digits with an optional leading +; up to 20, comma-separated, for a group)")
		return
	}
	if !s.allowSend() {
		writeErr(w, http.StatusTooManyRequests, "too many sends, wait a minute")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), webRequestTimeout)
	defer cancel()
	convID := req.ConversationID
	var err error
	if convID != "" {
		err = s.be.SendToConversation(ctx, convID, text)
	} else {
		convID, err = s.be.SendToNumber(ctx, req.Number, text)
	}
	if err != nil {
		logWebErr("send", err)
		writeErr(w, http.StatusBadGateway, "send failed: "+sendErrText(err))
		return
	}
	fmt.Fprintf(os.Stderr, "%s sent a message (%d chars) to conversation %s\n", s.now().Format("15:04:05"), utf8.RuneCountInString(text), convID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "conversation_id": convID})
}

type reactReq struct {
	ConversationID string `json:"conversation_id"`
	MessageID      string `json:"message_id"`
	Emoji          string `json:"emoji"`
	Action         string `json:"action"`
}

// validEmoji accepts a short emoji sequence: valid UTF-8 with no ASCII (letters, digits, spaces) or control characters.
func validEmoji(e string) bool {
	if e == "" || len(e) > webMaxEmojiBytes || !utf8.ValidString(e) {
		return false
	}
	for _, r := range e {
		if r < 0x80 || (r >= 0x80 && r < 0xa0) {
			return false
		}
	}
	return true
}

func (s *webServer) handleReact(w http.ResponseWriter, r *http.Request) {
	var req reactReq
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, webMaxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request body")
		return
	}
	switch {
	case !convIDRe.MatchString(req.ConversationID):
		writeErr(w, http.StatusBadRequest, "bad conversation id")
		return
	case !msgIDRe.MatchString(req.MessageID):
		writeErr(w, http.StatusBadRequest, "bad message id")
		return
	case !validEmoji(req.Emoji):
		writeErr(w, http.StatusBadRequest, "bad emoji")
		return
	case req.Action != "add" && req.Action != "remove" && req.Action != "switch":
		writeErr(w, http.StatusBadRequest, "action must be add, remove or switch")
		return
	}
	if !s.allowReact() {
		writeErr(w, http.StatusTooManyRequests, "too many reactions, wait a minute")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), webRequestTimeout)
	defer cancel()
	if err := s.be.SendReaction(ctx, req.ConversationID, req.MessageID, req.Emoji, req.Action); err != nil {
		logWebErr("react", err)
		writeErr(w, http.StatusBadGateway, "reaction failed: "+sendErrText(err))
		return
	}
	fmt.Fprintf(os.Stderr, "%s reaction %s in conversation %s\n", s.now().Format("15:04:05"), req.Action, req.ConversationID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// registerLinks lets the preview-image proxy serve the image of a preview the phone itself supplied.
func (s *webServer) registerLinks(ms []msgView) {
	for _, m := range ms {
		if m.Link != nil && m.linkImg != "" {
			s.pv.allowImage(m.Link.URL, m.linkImg)
		}
	}
}

type fullReq struct {
	MessageID string `json:"message_id"`
	Index     int    `json:"index"`
}

func (s *webServer) handleFullSize(w http.ResponseWriter, r *http.Request) {
	var req fullReq
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, webMaxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || !msgIDRe.MatchString(req.MessageID) || req.Index < 0 || req.Index >= webMaxMediaPerMsg {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if !s.allow(&s.fulls, webFullsPerMinute) {
		writeErr(w, http.StatusTooManyRequests, "too many requests, wait a minute")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), webRequestTimeout)
	defer cancel()
	v, err := s.be.RequestFull(ctx, req.MessageID, req.Index)
	if err == nil && v != nil {
		s.registerLinks([]msgView{*v})
		s.hub.publish(*v) // the page swaps the preview for the real media as soon as it has an id
	}
	switch {
	case errors.Is(err, errNoMedia):
		writeErr(w, http.StatusNotFound, "attachment unknown (reload the conversation)")
	case err != nil:
		logWebErr("fullsize", err)
		writeErr(w, http.StatusBadGateway, "the phone did not accept the request: "+sendErrText(err))
	default:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "updated": v != nil})
	}
}

func (s *webServer) handleEvents(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, ": connected\n\n")
	fl.Flush()
	ch, unsub := s.hub.subscribe()
	defer unsub()
	tick := time.NewTicker(webHeartbeat)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case m := <-ch:
			b, _ := json.Marshal(m)
			name := "message"
			if _, ok := m.(typingView); ok {
				name = "typing"
			}
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, b); err != nil {
				return
			}
			fl.Flush()
		case <-tick.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			fl.Flush()
		}
	}
}

// logWebErr logs what failed. For sending (and anything else that handles message text) only the error class is logged,
// since the error text could echo content. For loads that carry no message text (photos, media, thread loads, GIFs) it adds a
// short reason, with any URL and query string left out, so a failure can be diagnosed from the terminal.
func logWebErr(what string, err error) {
	if errors.Is(err, context.Canceled) {
		return // the browser gave up on the request (page reloaded, thread switched): not a failure worth a log line
	}
	if reasonSafe[what] {
		fmt.Fprintf(os.Stderr, "web: %s failed: %T: %s\n", what, err, errReason(err))
		return
	}
	fmt.Fprintf(os.Stderr, "web: %s failed: %T\n", what, err)
}

var reasonSafe = map[string]bool{"avatar": true, "media": true, "messages": true, "conversations": true, "fullsize": true, "gifs": true, "gifimg": true}

var urlInText = regexp.MustCompile(`https?://\S+`)

// errReason is the error text trimmed to its cause: a *url.Error is reduced to its operation and inner error, any URL left in
// the text is replaced, and the result is cut short.
func errReason(err error) string {
	s := err.Error()
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		s = ue.Op + ": " + ue.Err.Error()
	}
	s = urlInText.ReplaceAllString(strings.ReplaceAll(s, "\n", " "), "<url>")
	return clip(s, 200)
}

func sendErrText(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timed out (is the phone online?)"
	}
	return "the phone did not accept it; see the terminal running `gmsg web`"
}

// ---- loopback address handling -------------------------------------------------------------------------------

// webHosts validates that addr is a loopback host:port and returns the Host header values to accept.
func webHosts(addr string) ([]string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("--addr must be host:port: %w", err)
	}
	if port == "" || port == "0" {
		return nil, errors.New("--addr needs an explicit non-zero port")
	}
	if host != "localhost" {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return nil, fmt.Errorf("--addr must be a loopback address (127.0.0.1, ::1 or localhost), got %q", host)
		}
	}
	return []string{
		net.JoinHostPort("localhost", port),
		net.JoinHostPort("127.0.0.1", port),
		net.JoinHostPort("::1", port),
	}, nil
}

// ---- libgm backend -------------------------------------------------------------------------------------------

type gmBackend struct {
	cli *libgm.Client

	mu     sync.Mutex
	people map[string]cachedPeople
	media  map[string][]mediaRef // message id -> its attachments' (secret) download info
	mOrder []string

	contacts     *contactsView
	contactsAt   time.Time
	contactsLoad sync.Mutex
}

// remember keeps the download info of a message's attachments so /api/media can fetch them later. Bounded.
func (b *gmBackend) remember(m *gmproto.Message) {
	refs := mediaRefsOf(m)
	if len(refs) == 0 || m.GetMessageID() == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.media == nil {
		b.media = map[string][]mediaRef{}
	}
	if _, ok := b.media[m.GetMessageID()]; !ok {
		b.mOrder = append(b.mOrder, m.GetMessageID())
		if len(b.mOrder) > 3000 {
			delete(b.media, b.mOrder[0])
			b.mOrder = b.mOrder[1:]
		}
	}
	b.media[m.GetMessageID()] = refs
}

// RequestFull asks the phone to fetch the full-size media of an attachment that only has a preview. The result is not
// returned here: the phone answers with a message update that carries the media id.
func (b *gmBackend) RequestFull(ctx context.Context, messageID string, idx int) (*msgView, error) {
	b.mu.Lock()
	refs := b.media[messageID]
	b.mu.Unlock()
	if idx < 0 || idx >= len(refs) || refs[idx].action == "" {
		return nil, errNoMedia
	}
	msg, err := b.cli.GetFullSizeImage(ctx, messageID, refs[idx].action)
	if err != nil {
		return nil, err
	}
	if msg.GetMessageID() == "" {
		return nil, nil
	}
	b.remember(msg) // the answer is the message again, now with the media id and key
	v := msgFromMessageIn(msg, b.peopleFor(ctx, msg.GetConversationID()))
	return &v, nil
}

func (b *gmBackend) Media(ctx context.Context, messageID string, idx int, thumb bool) (*mediaStream, error) {
	b.mu.Lock()
	refs := b.media[messageID]
	b.mu.Unlock()
	if idx < 0 || idx >= len(refs) {
		return nil, errNoMedia
	}
	r := refs[idx]
	switch {
	case !thumb && r.id != "":
		rc, _, err := b.cli.DownloadMedia(ctx, r.id, r.key)
		if err != nil {
			return nil, err
		}
		return &mediaStream{Body: rc, Mime: r.mime, Name: r.name}, nil
	case r.thumbID != "" && len(r.thumbKey) > 0: // small preview (also the best available while the full media is pending)
		rc, _, err := b.cli.DownloadMedia(ctx, r.thumbID, r.thumbKey)
		if err != nil {
			return nil, err
		}
		return &mediaStream{Body: rc}, nil
	case len(r.inline) > 0:
		return &mediaStream{Body: io.NopCloser(bytes.NewReader(r.inline))}, nil
	}
	return nil, errNoMedia
}

type cachedPeople struct {
	pp people
	at time.Time
}

// peopleFor returns a conversation's participants (cached for 10 minutes). On failure it returns nil, and reactions
// then show as "Someone" and never as yours, rather than guessing.
func (b *gmBackend) peopleFor(ctx context.Context, convID string) people {
	b.mu.Lock()
	if e, ok := b.people[convID]; ok && time.Since(e.at) < 10*time.Minute {
		b.mu.Unlock()
		return e.pp
	}
	b.mu.Unlock()
	c, err := b.cli.GetConversation(ctx, convID)
	if err != nil || c == nil {
		return nil
	}
	pp := peopleFromConversation(c)
	b.mu.Lock()
	if b.people == nil || len(b.people) > 300 {
		b.people = map[string]cachedPeople{}
	}
	b.people[convID] = cachedPeople{pp, time.Now()}
	b.mu.Unlock()
	return pp
}

func (b *gmBackend) Conversations(ctx context.Context, n int) ([]convView, error) {
	resp, err := b.cli.ListConversations(ctx, &gmproto.ListConversationsRequest{
		Count:  int64(n),
		Folder: gmproto.ListConversationsRequest_INBOX,
	})
	if err != nil {
		return nil, err
	}
	var out []convView
	for _, c := range resp.GetConversations() {
		cv := convView{
			ID:      c.GetConversationID(),
			Name:    c.GetName(),
			Preview: c.GetLatestMessage().GetDisplayContent(),
			Unread:  c.GetUnread(),
			LastMs:  messageTime(c.GetLastMessageTimestamp()).UnixMilli(),
			Type:    c.GetType().String(),
			Group:   c.GetIsGroupChat(),
		}
		if tb, ok := parseTapback(cv.Preview); ok && !tb.Remove && tb.Emoji != "" {
			cv.React = tb.Emoji
		}
		pp := peopleFromConversation(c)
		for _, p := range c.GetParticipants() {
			id := p.GetID().GetParticipantID()
			if p.GetIsMe() || id == "" {
				continue
			}
			if !cv.Group {
				cv.Avatar = id
				cv.Number = p.GetID().GetNumber()
				break
			}
			if len(cv.Members) < 4 {
				cv.Members = append(cv.Members, memberView{Name: pp[id].name, Avatar: id})
			}
		}
		out = append(out, cv)
	}
	return out, nil
}

func (b *gmBackend) Avatar(ctx context.Context, participantID string) ([]byte, error) {
	resp, err := b.cli.GetParticipantThumbnail(ctx, participantID)
	if err != nil {
		return nil, err
	}
	for _, t := range resp.GetThumbnail() {
		if t.GetIdentifier() == participantID {
			return t.GetData().GetImageBuffer(), nil
		}
	}
	return nil, nil
}

// webPageSize is how many messages one request to the phone asks for; longer histories are read page by page.
const webPageSize = 50

func (b *gmBackend) Messages(ctx context.Context, convID string, n int) ([]msgView, bool, error) {
	var cur *gmproto.Cursor
	var all []*gmproto.Message
	seen := map[string]bool{}
	more := false
	for len(all) < n {
		count := min(webPageSize, n-len(all))
		resp, err := b.cli.FetchMessages(ctx, convID, int64(count), cur)
		if err != nil {
			if len(all) == 0 {
				return nil, false, err
			}
			more = true // a later page failed: show what we have, older ones can be asked for again
			break
		}
		got := 0
		for _, m := range resp.GetMessages() {
			if !seen[m.GetMessageID()] {
				seen[m.GetMessageID()] = true
				all = append(all, m)
				got++
			}
		}
		more = resp.GetCursor() != nil
		if got == 0 || !more {
			more = more && got > 0
			break
		}
		cur = resp.GetCursor()
	}
	pp := b.peopleFor(ctx, convID)
	var out []msgView
	for _, m := range all {
		b.remember(m)
		out = append(out, msgFromMessageIn(m, pp))
	}
	return out, more, nil
}

// buildSendRequest makes the same request as `gmsg send`: RCS when the chat is RCS-capable and in auto mode.
func buildSendRequest(c *gmproto.Conversation, text, id string) *gmproto.SendMessageRequest {
	return &gmproto.SendMessageRequest{
		ConversationID: c.GetConversationID(),
		MessagePayload: &gmproto.MessagePayload{
			TmpID:          id,
			TmpID2:         id,
			ConversationID: c.GetConversationID(),
			ParticipantID:  c.GetDefaultOutgoingID(),
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: text}},
			}},
		},
		SIMPayload: c.GetSimCard().GetSIMData().GetSIMPayload(),
		TmpID:      id,
		ForceRCS:   c.GetType() == gmproto.ConversationType_RCS && c.GetSendMode() == gmproto.ConversationSendMode_SEND_MODE_AUTO,
	}
}

// buildMediaRequest is buildSendRequest for one uploaded attachment, with an optional caption as a second part (the
// shape the upstream bridge sends).
func buildMediaRequest(c *gmproto.Conversation, media *gmproto.MediaContent, caption, id string) *gmproto.SendMessageRequest {
	req := buildSendRequest(c, "", id)
	info := []*gmproto.MessageInfo{{Data: &gmproto.MessageInfo_MediaContent{MediaContent: media}}}
	if caption != "" {
		info = append(info, &gmproto.MessageInfo{Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: caption}}})
	}
	req.MessagePayload.MessageInfo = info
	return req
}

func (b *gmBackend) SendMedia(ctx context.Context, convID, number, text string, files []uploadFile) (string, int, error) {
	var c *gmproto.Conversation
	if convID != "" {
		got, err := b.cli.GetConversation(ctx, convID)
		if err != nil {
			return "", 0, err
		}
		if got.GetConversationID() == "" {
			return "", 0, errors.New("conversation not found")
		}
		c = got
	} else {
		conv, err := b.cli.GetOrCreateConversation(ctx, &gmproto.GetOrCreateConversationRequest{
			Numbers: contactNumbers(splitNumbers(number)),
		})
		if err != nil {
			return "", 0, err
		}
		c = conv.GetConversation()
		if c.GetConversationID() == "" {
			return "", 0, fmt.Errorf("no conversation returned (status %s)", conv.GetStatus())
		}
	}
	for i, f := range files {
		mc, err := b.cli.UploadMedia(ctx, f.Data, f.Name, f.Mime)
		if err != nil {
			return c.GetConversationID(), i, fmt.Errorf("upload of %s failed: %w", f.Name, err)
		}
		caption := ""
		if i == 0 {
			caption = text
		}
		resp, err := b.cli.SendMessage(ctx, buildMediaRequest(c, mc, caption, randomID()))
		if err != nil {
			return c.GetConversationID(), i, err
		}
		if resp.GetStatus() != gmproto.SendMessageResponse_SUCCESS {
			return c.GetConversationID(), i, fmt.Errorf("send not successful: %s", resp.GetStatus())
		}
	}
	return c.GetConversationID(), len(files), nil
}

func (b *gmBackend) sendTo(ctx context.Context, c *gmproto.Conversation, text string) error {
	resp, err := b.cli.SendMessage(ctx, buildSendRequest(c, text, randomID()))
	if err != nil {
		return err
	}
	if resp.GetStatus() != gmproto.SendMessageResponse_SUCCESS {
		return fmt.Errorf("send not successful: %s", resp.GetStatus())
	}
	return nil
}

func (b *gmBackend) SendToConversation(ctx context.Context, convID, text string) error {
	c, err := b.cli.GetConversation(ctx, convID)
	if err != nil {
		return err
	}
	if c.GetConversationID() == "" {
		return errors.New("conversation not found")
	}
	return b.sendTo(ctx, c, text)
}

// splitNumbers parses "+14155550100" or a comma-separated list of up to webMaxRecipients numbers (a new group); nil if any
// item is not a phone number.
func splitNumbers(s string) []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if !numberRe.MatchString(p) {
			return nil
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	if len(out) == 0 || len(out) > webMaxRecipients {
		return nil
	}
	return out
}

func contactNumbers(nums []string) []*gmproto.ContactNumber {
	out := make([]*gmproto.ContactNumber, 0, len(nums))
	for _, n := range nums {
		out = append(out, &gmproto.ContactNumber{MysteriousInt: 2, Number: n, Number2: n})
	}
	return out
}

func (b *gmBackend) SendToNumber(ctx context.Context, number, text string) (string, error) {
	conv, err := b.cli.GetOrCreateConversation(ctx, &gmproto.GetOrCreateConversationRequest{
		Numbers: contactNumbers(splitNumbers(number)),
	})
	if err != nil {
		return "", err
	}
	c := conv.GetConversation()
	if c.GetConversationID() == "" {
		return "", fmt.Errorf("no conversation returned (status %s)", conv.GetStatus())
	}
	return c.GetConversationID(), b.sendTo(ctx, c, text)
}

// buildReactionRequest mirrors the upstream bridge: ReactionData from the emoji, the chat's SIM payload.
func buildReactionRequest(c *gmproto.Conversation, messageID, emoji string, action gmproto.SendReactionRequest_Action) *gmproto.SendReactionRequest {
	return &gmproto.SendReactionRequest{
		MessageID:    messageID,
		ReactionData: gmproto.MakeReactionData(emoji),
		Action:       action,
		SIMPayload:   c.GetSimCard().GetSIMData().GetSIMPayload(),
	}
}

func (b *gmBackend) SendReaction(ctx context.Context, convID, messageID, emoji, action string) error {
	var act gmproto.SendReactionRequest_Action
	switch action {
	case "add":
		act = gmproto.SendReactionRequest_ADD
	case "remove":
		act = gmproto.SendReactionRequest_REMOVE
	case "switch":
		act = gmproto.SendReactionRequest_SWITCH
	default:
		return errors.New("bad reaction action")
	}
	c, err := b.cli.GetConversation(ctx, convID)
	if err != nil {
		return err
	}
	resp, err := b.cli.SendReaction(ctx, buildReactionRequest(c, messageID, emoji, act))
	if err != nil {
		return err
	}
	if !resp.GetSuccess() {
		return errors.New("the phone did not accept the reaction")
	}
	return nil
}

// ---- command -------------------------------------------------------------------------------------------------

func cmdWeb(ctx context.Context, args []string, verbose bool) error {
	fs := flag.NewFlagSet("web", flag.ContinueOnError)
	addr := fs.String("addr", webDefaultAddr, "loopback host:port to listen on")
	autoPrev := fs.Bool("auto-previews", false, "fetch link previews automatically (reveals your IP to every linked site; default asks per link)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	hosts, err := webHosts(*addr)
	if err != nil {
		return err
	}
	ad, err := loadSession()
	if err != nil {
		return fmt.Errorf("no session (%v); run `gmsg pair` first", err)
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	startKeepAlive(ctx, ad) // renew the Google cookies now and every ten minutes while this runs
	a, err := connectApp(ctx, ad, verbose)
	if err != nil {
		_ = ln.Close()
		return err
	}
	defer a.close()

	token := newToken()
	gb := &gmBackend{cli: a.cli}
	srv := newWebServer(gb, token, append(hosts, *addr))
	srv.autoPreviews = *autoPrev
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case evt := <-a.msgs:
				if !evt.IsOld {
					pctx, pcancel := context.WithTimeout(ctx, 5*time.Second)
					gb.remember(evt.Message)
					mv := msgFromMessageIn(evt.Message, gb.peopleFor(pctx, evt.Message.GetConversationID()))
					srv.registerLinks([]msgView{mv})
					srv.hub.publish(mv)
					pcancel()
				}
			case t := <-a.typing:
				if t.GetConversationID() == "" {
					continue
				}
				pctx, pcancel := context.WithTimeout(ctx, 5*time.Second)
				who := gb.peopleFor(pctx, t.GetConversationID()).nameForNumber(t.GetUser().GetNumber())
				pcancel()
				srv.hub.publishTyping(typingView{ConversationID: t.GetConversationID(), Who: who, Typing: t.GetType() == gmproto.TypingTypes_STARTED_TYPING})
			}
		}
	}()
	httpSrv := &http.Server{Handler: srv.handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	errc := make(chan error, 1)
	go func() { errc <- httpSrv.Serve(ln) }()
	fmt.Fprintf(os.Stderr, "gmsg web is running. Open this URL (the token in it is valid for this run only):\n\n  http://%s/#%s\n\nCtrl-C to stop. Sending needs no confirmation: the Send button is it.\n", *addr, token)
	select {
	case <-ctx.Done():
	case err := <-a.fatal:
		_ = httpSrv.Close()
		return err
	case err := <-errc:
		return err
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdown)
	return nil
}
