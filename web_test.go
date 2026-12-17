package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"google.golang.org/protobuf/proto"
)

const testToken = "tok-0123456789abcdef"

type fakeBE struct {
	mu          sync.Mutex
	sentConv    [][2]string // convID, text
	sentNum     [][2]string // number, text
	sentMedia   []sentMedia
	askedN      []int
	more        bool
	delay       time.Duration // how long sends take (browser tests of races)
	extraConv   bool          // also list a second conversation "Bob" (c2)
	unread      bool          // mark c1 unread on the phone
	partial     int           // files "already sent" when SendMedia fails
	err         error
	avatarCalls int
	fullReqs    int
	msgs        []msgView // when set, the thread Messages returns
}

func (f *fakeBE) Conversations(ctx context.Context, n int) ([]convView, error) {
	out := []convView{{ID: "c1", Name: "Alice", Preview: "hi", LastMs: 5, Unread: f.unread}}
	if f.extraConv {
		out = append(out, convView{ID: "c2", Name: "Bob", Preview: "yo", LastMs: 4})
	}
	return out, f.err
}

func (f *fakeBE) Messages(ctx context.Context, id string, n int) ([]msgView, bool, error) {
	f.mu.Lock()
	f.askedN = append(f.askedN, n)
	f.mu.Unlock()
	if f.msgs != nil {
		return f.msgs, false, f.err
	}
	return []msgView{{ID: "m2", ConversationID: id, Dir: "out", Text: "second", TimeMs: 20}, {ID: "m1", ConversationID: id, Dir: "in", Text: "first", TimeMs: 10}}, f.more, f.err
}

func (f *fakeBE) Contacts(ctx context.Context) (contactsView, error) {
	return contactsView{
		Top: []contactView{{ID: "k1", PID: "p1", Name: "Kim Doe", Number: "+14155550101", Display: "(415) 555-0101"}},
		All: []contactView{{ID: "k1", Name: "Kim Doe", Number: "+14155550101"}, {ID: "k2", Name: "Alex Smith", Number: "+14155550102"}},
	}, f.err
}

func (f *fakeBE) Avatar(ctx context.Context, id string) ([]byte, error) {
	f.mu.Lock()
	f.avatarCalls++
	f.mu.Unlock()
	switch id {
	case "p1":
		return []byte("\x89PNG\r\n\x1a\n0000"), f.err
	case "bad":
		return []byte("<html><script>alert(1)</script>"), nil
	}
	return nil, f.err
}

func (f *fakeBE) Media(ctx context.Context, id string, idx int, thumb bool) (*mediaStream, error) {
	switch id {
	case "png":
		return &mediaStream{Body: io.NopCloser(strings.NewReader("\x89PNG\r\n\x1a\n....")), Mime: "image/png", Name: "a.png"}, nil
	case "evil":
		return &mediaStream{Body: io.NopCloser(strings.NewReader("<html><script>alert(1)</script></html>")), Mime: "image/png", Name: "x\".html"}, nil
	case "svg":
		return &mediaStream{Body: io.NopCloser(strings.NewReader("<svg xmlns='http://www.w3.org/2000/svg'><script>alert(1)</script></svg>")), Mime: "image/svg+xml", Name: "a.svg"}, nil
	case "mp4":
		return &mediaStream{Body: io.NopCloser(strings.NewReader("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom")), Mime: "video/mp4", Name: "v.mp4"}, nil
	}
	return nil, errNoMedia
}

func (f *fakeBE) RequestFull(ctx context.Context, id string, idx int) (*msgView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id != "pending" {
		return nil, errNoMedia
	}
	f.fullReqs++
	return &msgView{ID: "pending", ConversationID: "c1", Dir: "in", Media: []mediaView{{Kind: "image", Full: true}}}, f.err
}

func (f *fakeBE) SendToConversation(ctx context.Context, id, text string) error {
	time.Sleep(f.delay)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.sentConv = append(f.sentConv, [2]string{id, text})
	return nil
}

type sentMedia struct {
	Conv, Number, Text string
	Files              []uploadFile
}

func (f *fakeBE) SendMedia(ctx context.Context, conv, number, text string, files []uploadFile) (string, int, error) {
	time.Sleep(f.delay)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return "", f.partial, f.err
	}
	f.sentMedia = append(f.sentMedia, sentMedia{conv, number, text, files})
	if conv == "" {
		conv = "c-new"
	}
	return conv, len(files), nil
}

func (f *fakeBE) SendToNumber(ctx context.Context, number, text string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return "", f.err
	}
	f.sentNum = append(f.sentNum, [2]string{number, text})
	return "c-new", nil
}

func testServer(t *testing.T, be *fakeBE) (*webServer, *httptest.Server, string) {
	t.Helper()
	ts := httptest.NewServer(nil)
	host := strings.TrimPrefix(ts.URL, "http://")
	s := newWebServer(be, testToken, []string{host})
	ts.Config.Handler = s.handler()
	t.Cleanup(ts.Close)
	return s, ts, host
}

func do(t *testing.T, method, url string, hdr map[string]string, body string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func postHdr(host string) map[string]string {
	return map[string]string{"X-Gmsg-Token": testToken, "Origin": "http://" + host, "Content-Type": "application/json"}
}

// ---- auth and request guards ---------------------------------------------------------------------------------

func TestAPIRequiresToken(t *testing.T) {
	_, ts, _ := testServer(t, &fakeBE{})
	for _, hdr := range []map[string]string{nil, {"X-Gmsg-Token": "wrong"}, {"X-Gmsg-Token": ""}} {
		resp, _ := do(t, "GET", ts.URL+"/api/conversations", hdr, "")
		if resp.StatusCode != 401 {
			t.Fatalf("hdr %v: got %d, want 401", hdr, resp.StatusCode)
		}
	}
	resp, body := do(t, "GET", ts.URL+"/api/conversations", map[string]string{"X-Gmsg-Token": testToken}, "")
	if resp.StatusCode != 200 || !strings.Contains(body, "Alice") {
		t.Fatalf("got %d %s", resp.StatusCode, body)
	}
}

func TestTokenInQueryStringIsNotAccepted(t *testing.T) {
	_, ts, _ := testServer(t, &fakeBE{})
	resp, _ := do(t, "GET", ts.URL+"/api/conversations?token="+testToken, nil, "")
	if resp.StatusCode != 401 {
		t.Fatalf("got %d", resp.StatusCode)
	}
}

func TestWrongHostIsRefusedEvenWithToken(t *testing.T) {
	_, ts, _ := testServer(t, &fakeBE{})
	for _, h := range []string{"evil.example.com", "evil.example.com:8765", "127.0.0.1.evil.test"} {
		resp, _ := do(t, "GET", ts.URL+"/api/conversations", map[string]string{"X-Gmsg-Token": testToken, "Host": h}, "")
		if resp.StatusCode != 403 {
			t.Fatalf("host %s: got %d, want 403", h, resp.StatusCode)
		}
		resp, _ = do(t, "GET", ts.URL+"/", map[string]string{"Host": h}, "")
		if resp.StatusCode != 403 {
			t.Fatalf("index with host %s: got %d, want 403", h, resp.StatusCode)
		}
	}
}

func TestIndexAndAssetsAreServedWithoutTokenAndWithStrictHeaders(t *testing.T) {
	_, ts, _ := testServer(t, &fakeBE{})
	for path, ctype := range map[string]string{"/": "text/html", "/app.js": "text/javascript", "/app.css": "text/css"} {
		resp, body := do(t, "GET", ts.URL+path, nil, "")
		if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), ctype) {
			t.Fatalf("%s: %d %s", path, resp.StatusCode, resp.Header.Get("Content-Type"))
		}
		if strings.Contains(body, testToken) {
			t.Fatalf("%s leaks the token", path)
		}
		csp := resp.Header.Get("Content-Security-Policy")
		if !strings.Contains(csp, "default-src 'none'") || strings.Contains(csp, "unsafe-inline") || strings.Contains(csp, "unsafe-eval") {
			t.Fatalf("weak CSP: %q", csp)
		}
		if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("missing headers on %s", path)
		}
	}
}

func TestFrontendNeverUsesInnerHTMLOrInlineScripts(t *testing.T) {
	js, _ := webFS.ReadFile("web/app.js")
	html, _ := webFS.ReadFile("web/index.html")
	for _, bad := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "new Function"} {
		if strings.Contains(string(js), bad) {
			t.Fatalf("app.js uses %s", bad)
		}
	}
	if strings.Contains(string(html), "<script>") || strings.Contains(string(html), "onclick") {
		t.Fatal("index.html has inline script or handler")
	}
}

// ---- send ----------------------------------------------------------------------------------------------------

func TestSendToConversation(t *testing.T) {
	be := &fakeBE{}
	_, ts, host := testServer(t, be)
	resp, body := do(t, "POST", ts.URL+"/api/send", postHdr(host), `{"conversation_id":"c1","text":"  hello there  "}`)
	if resp.StatusCode != 200 {
		t.Fatalf("got %d %s", resp.StatusCode, body)
	}
	if len(be.sentConv) != 1 || be.sentConv[0] != [2]string{"c1", "hello there"} {
		t.Fatalf("sent %v", be.sentConv)
	}
}

func TestSendToNewNumber(t *testing.T) {
	be := &fakeBE{}
	_, ts, host := testServer(t, be)
	resp, body := do(t, "POST", ts.URL+"/api/send", postHdr(host), `{"number":"+14155550100","text":"hi"}`)
	if resp.StatusCode != 200 || !strings.Contains(body, "c-new") {
		t.Fatalf("got %d %s", resp.StatusCode, body)
	}
	if len(be.sentNum) != 1 || be.sentNum[0] != [2]string{"+14155550100", "hi"} {
		t.Fatalf("sent %v", be.sentNum)
	}
}

func TestSendRejectsCrossOriginAndMissingOrigin(t *testing.T) {
	be := &fakeBE{}
	_, ts, host := testServer(t, be)
	for _, origin := range []string{"", "http://evil.example.com", "https://" + host, "null", "http://" + host + ".evil.test"} {
		h := postHdr(host)
		if origin == "" {
			delete(h, "Origin")
		} else {
			h["Origin"] = origin
		}
		resp, _ := do(t, "POST", ts.URL+"/api/send", h, `{"conversation_id":"c1","text":"x"}`)
		if resp.StatusCode != 403 {
			t.Fatalf("origin %q: got %d, want 403", origin, resp.StatusCode)
		}
	}
	if len(be.sentConv) != 0 {
		t.Fatalf("a cross-origin request sent: %v", be.sentConv)
	}
}

func TestSendRejectsWrongTokenAndContentType(t *testing.T) {
	be := &fakeBE{}
	_, ts, host := testServer(t, be)
	h := postHdr(host)
	h["X-Gmsg-Token"] = "nope"
	if resp, _ := do(t, "POST", ts.URL+"/api/send", h, `{"conversation_id":"c1","text":"x"}`); resp.StatusCode != 401 {
		t.Fatalf("got %d", resp.StatusCode)
	}
	h = postHdr(host)
	h["Content-Type"] = "text/plain"
	if resp, _ := do(t, "POST", ts.URL+"/api/send", h, `{"conversation_id":"c1","text":"x"}`); resp.StatusCode != 415 {
		t.Fatalf("got %d", resp.StatusCode)
	}
	if len(be.sentConv) != 0 {
		t.Fatal("sent")
	}
}

func TestSendValidation(t *testing.T) {
	be := &fakeBE{}
	_, ts, host := testServer(t, be)
	long := strings.Repeat("x", webMaxTextRunes+1)
	cases := map[string]string{
		"empty text":         `{"conversation_id":"c1","text":"   "}`,
		"too long":           `{"conversation_id":"c1","text":"` + long + `"}`,
		"neither target":     `{"text":"x"}`,
		"both targets":       `{"conversation_id":"c1","number":"+14155550100","text":"x"}`,
		"bad conversation":   `{"conversation_id":"c1; drop","text":"x"}`,
		"bad number":         `{"number":"call me","text":"x"}`,
		"unknown field":      `{"conversation_id":"c1","text":"x","extra":1}`,
		"not json":           `hello`,
		"short number":       `{"number":"12","text":"x"}`,
		"conversation slash": `{"conversation_id":"../etc","text":"x"}`,
	}
	for name, body := range cases {
		resp, _ := do(t, "POST", ts.URL+"/api/send", postHdr(host), body)
		if resp.StatusCode != 400 {
			t.Errorf("%s: got %d, want 400", name, resp.StatusCode)
		}
	}
	if len(be.sentConv)+len(be.sentNum) != 0 {
		t.Fatal("an invalid request sent something")
	}
}

func TestSendBodyIsSizeCapped(t *testing.T) {
	_, ts, host := testServer(t, &fakeBE{})
	resp, _ := do(t, "POST", ts.URL+"/api/send", postHdr(host), `{"conversation_id":"c1","text":"`+strings.Repeat("x", webMaxBodyBytes+10)+`"}`)
	if resp.StatusCode != 400 {
		t.Fatalf("got %d", resp.StatusCode)
	}
}

func TestSendIsRateLimited(t *testing.T) {
	be := &fakeBE{}
	s, ts, host := testServer(t, be)
	now := time.Now()
	s.now = func() time.Time { return now }
	for i := 0; i < webSendsPerMinute; i++ {
		if resp, _ := do(t, "POST", ts.URL+"/api/send", postHdr(host), `{"conversation_id":"c1","text":"x"}`); resp.StatusCode != 200 {
			t.Fatalf("send %d: got %d", i, resp.StatusCode)
		}
	}
	if resp, _ := do(t, "POST", ts.URL+"/api/send", postHdr(host), `{"conversation_id":"c1","text":"x"}`); resp.StatusCode != 429 {
		t.Fatalf("got %d, want 429", resp.StatusCode)
	}
	now = now.Add(61 * time.Second)
	if resp, _ := do(t, "POST", ts.URL+"/api/send", postHdr(host), `{"conversation_id":"c1","text":"x"}`); resp.StatusCode != 200 {
		t.Fatalf("after the window: got %d", resp.StatusCode)
	}
}

func TestSendFailureDoesNotEchoMessageText(t *testing.T) {
	be := &fakeBE{err: errors.New("boom: secret message text")}
	_, ts, host := testServer(t, be)
	resp, body := do(t, "POST", ts.URL+"/api/send", postHdr(host), `{"conversation_id":"c1","text":"secret message text"}`)
	if resp.StatusCode != 502 || strings.Contains(body, "secret") {
		t.Fatalf("got %d %s", resp.StatusCode, body)
	}
}

func TestGetOnSendIsNotAllowed(t *testing.T) {
	_, ts, _ := testServer(t, &fakeBE{})
	resp, _ := do(t, "GET", ts.URL+"/api/send", map[string]string{"X-Gmsg-Token": testToken}, "")
	if resp.StatusCode != 405 {
		t.Fatalf("got %d", resp.StatusCode)
	}
}

// ---- read paths ----------------------------------------------------------------------------------------------

func TestMessagesAreSortedOldestFirstAndIDValidated(t *testing.T) {
	_, ts, _ := testServer(t, &fakeBE{})
	h := map[string]string{"X-Gmsg-Token": testToken}
	resp, body := do(t, "GET", ts.URL+"/api/messages?c=c1", h, "")
	if resp.StatusCode != 200 || strings.Index(body, "first") > strings.Index(body, "second") {
		t.Fatalf("got %d %s", resp.StatusCode, body)
	}
	for _, bad := range []string{"", "a b", "x/../y", "<script>"} {
		resp, _ = do(t, "GET", ts.URL+"/api/messages?c="+strings.ReplaceAll(bad, " ", "%20"), h, "")
		if resp.StatusCode != 400 {
			t.Fatalf("id %q: got %d", bad, resp.StatusCode)
		}
	}
}

func TestEventsStreamDeliversPublishedMessages(t *testing.T) {
	s, ts, _ := testServer(t, &fakeBE{})
	req, _ := http.NewRequest("GET", ts.URL+"/api/events", nil)
	req.Header.Set("X-Gmsg-Token", testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("content type %q", resp.Header.Get("Content-Type"))
	}
	r := bufio.NewReader(resp.Body)
	if line, _ := r.ReadString('\n'); !strings.HasPrefix(line, ": connected") {
		t.Fatalf("first line %q", line)
	}
	_, _ = r.ReadString('\n')
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		s.hub.publish(msgView{ID: "m9", ConversationID: "c1", Dir: "in", Text: "live!"})
		done := make(chan string, 1)
		go func() { l, _ := r.ReadString('\n'); done <- l }()
		select {
		case l := <-done:
			if strings.HasPrefix(l, "data: ") && strings.Contains(l, "live!") {
				return
			}
		case <-time.After(300 * time.Millisecond):
		}
	}
	t.Fatal("no event received")
}

func TestEventsRequireToken(t *testing.T) {
	_, ts, _ := testServer(t, &fakeBE{})
	resp, _ := do(t, "GET", ts.URL+"/api/events", nil, "")
	if resp.StatusCode != 401 {
		t.Fatalf("got %d", resp.StatusCode)
	}
}

func TestHubDropsForSlowSubscribersWithoutBlocking(t *testing.T) {
	h := newHub()
	ch, unsub := h.subscribe()
	defer unsub()
	done := make(chan struct{})
	go func() {
		for i := 0; i < 500; i++ {
			h.publish(msgView{ID: "x"})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("publish blocked on a slow subscriber")
	}
	if len(ch) == 0 {
		t.Fatal("nothing queued")
	}
}

// ---- addresses, mapping, requests ----------------------------------------------------------------------------

func TestWebHostsOnlyAcceptsLoopback(t *testing.T) {
	for _, ok := range []string{"127.0.0.1:8765", "localhost:9000", "[::1]:8765", "127.0.0.2:80"} {
		if _, err := webHosts(ok); err != nil {
			t.Errorf("%s rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"0.0.0.0:8765", ":8765", "192.168.1.5:80", "100.64.1.2:80", "example.com:80", "127.0.0.1:0", "127.0.0.1", "[::]:80", "localhost.evil.test:80"} {
		if _, err := webHosts(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

func TestTokenIsRandomAndLong(t *testing.T) {
	a, b := newToken(), newToken()
	if len(a) != 64 || a == b {
		t.Fatalf("bad tokens %q %q", a, b)
	}
}

func TestMsgFromMessageMapsDirectionSenderAndTime(t *testing.T) {
	in := &gmproto.Message{
		MessageID: "m1", ConversationID: "c1", Timestamp: 1_700_000_000_000_000,
		MessageStatus:     &gmproto.MessageStatus{Status: gmproto.MessageStatusType(100)},
		SenderParticipant: &gmproto.Participant{FullName: "Alice"},
		MessageInfo:       []*gmproto.MessageInfo{{Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "hello"}}}},
	}
	v := msgFromMessage(in)
	if v.Dir != "in" || v.Sender != "Alice" || v.Text != "hello" || v.TimeMs != 1_700_000_000_000 || v.ID != "m1" {
		t.Fatalf("%+v", v)
	}
	out := &gmproto.Message{MessageID: "m2", MessageStatus: &gmproto.MessageStatus{Status: gmproto.MessageStatusType(1)}}
	if v := msgFromMessage(out); v.Dir != "out" || v.Sender != "me" {
		t.Fatalf("%+v", v)
	}
}

func TestBuildSendRequestUsesRCSOnlyWhenAutoRCS(t *testing.T) {
	c := &gmproto.Conversation{ConversationID: "c1", DefaultOutgoingID: "p7", Type: gmproto.ConversationType_RCS, SendMode: gmproto.ConversationSendMode_SEND_MODE_AUTO}
	r := buildSendRequest(c, "hi", "tmp1")
	if !r.ForceRCS || r.ConversationID != "c1" || r.TmpID != "tmp1" || r.MessagePayload.ParticipantID != "p7" ||
		r.MessagePayload.MessageInfo[0].GetMessageContent().GetContent() != "hi" {
		t.Fatalf("%+v", r)
	}
	c.Type = gmproto.ConversationType_SMS
	if buildSendRequest(c, "hi", "t").ForceRCS {
		t.Fatal("ForceRCS set for SMS")
	}
}

// ---- avatars ---------------------------------------------------------------------------------------------------

func TestAvatarServedAndCached(t *testing.T) {
	be := &fakeBE{}
	_, ts, _ := testServer(t, be)
	h := map[string]string{"X-Gmsg-Token": testToken}
	for i := 0; i < 3; i++ {
		resp, body := do(t, "GET", ts.URL+"/api/avatar?p=p1", h, "")
		if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/png" || !strings.HasPrefix(body, "\x89PNG") {
			t.Fatalf("got %d %q %q", resp.StatusCode, resp.Header.Get("Content-Type"), body)
		}
	}
	if be.avatarCalls != 1 {
		t.Fatalf("phone asked %d times, want 1 (cache)", be.avatarCalls)
	}
}

func TestAvatarMissIsCachedAnd404(t *testing.T) {
	be := &fakeBE{}
	_, ts, _ := testServer(t, be)
	h := map[string]string{"X-Gmsg-Token": testToken}
	for i := 0; i < 2; i++ {
		if resp, _ := do(t, "GET", ts.URL+"/api/avatar?p=nobody", h, ""); resp.StatusCode != 404 {
			t.Fatalf("got %d", resp.StatusCode)
		}
	}
	if be.avatarCalls != 1 {
		t.Fatalf("miss not cached: %d calls", be.avatarCalls)
	}
}

func TestAvatarRejectsNonImagesBadIDsAndNoToken(t *testing.T) {
	_, ts, _ := testServer(t, &fakeBE{})
	h := map[string]string{"X-Gmsg-Token": testToken}
	if resp, _ := do(t, "GET", ts.URL+"/api/avatar?p=bad", h, ""); resp.StatusCode != 404 {
		t.Fatalf("html payload served: %d", resp.StatusCode)
	}
	for _, id := range []string{"", "a b", "../x", strings.Repeat("a", 200)} {
		if resp, _ := do(t, "GET", ts.URL+"/api/avatar?p="+id, h, ""); resp.StatusCode != 400 {
			t.Fatalf("id %q: got %d", id, resp.StatusCode)
		}
	}
	if resp, _ := do(t, "GET", ts.URL+"/api/avatar?p=p1", nil, ""); resp.StatusCode != 401 {
		t.Fatalf("no token: %d", resp.StatusCode)
	}
}

func TestAvatarPhoneErrorNotCached(t *testing.T) {
	be := &fakeBE{err: context.DeadlineExceeded}
	_, ts, _ := testServer(t, be)
	h := map[string]string{"X-Gmsg-Token": testToken}
	if resp, _ := do(t, "GET", ts.URL+"/api/avatar?p=p1", h, ""); resp.StatusCode != 502 {
		t.Fatalf("got %d", resp.StatusCode)
	}
	be.mu.Lock()
	be.err = nil
	be.mu.Unlock()
	if resp, _ := do(t, "GET", ts.URL+"/api/avatar?p=p1", h, ""); resp.StatusCode != 200 {
		t.Fatalf("after recovery got %d", resp.StatusCode)
	}
}

// ---- attachments ---------------------------------------------------------------------------------------------------

func TestMediaServesRealImagesInline(t *testing.T) {
	_, ts, _ := testServer(t, &fakeBE{})
	h := map[string]string{"X-Gmsg-Token": testToken}
	resp, body := do(t, "GET", ts.URL+"/api/media?m=png&i=0", h, "")
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/png" || resp.Header.Get("Content-Disposition") != "" || !strings.HasPrefix(body, "\x89PNG") {
		t.Fatalf("%d %q %q", resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("Content-Disposition"))
	}
	resp, _ = do(t, "GET", ts.URL+"/api/media?m=mp4&i=0", h, "")
	if resp.Header.Get("Content-Type") != "video/mp4" || resp.Header.Get("Content-Disposition") != "" {
		t.Fatalf("video: %q", resp.Header.Get("Content-Type"))
	}
}

func TestMediaNeverServesMarkupInline(t *testing.T) {
	_, ts, _ := testServer(t, &fakeBE{})
	h := map[string]string{"X-Gmsg-Token": testToken}
	for _, id := range []string{"evil", "svg"} {
		resp, _ := do(t, "GET", ts.URL+"/api/media?m="+id+"&i=0", h, "")
		if resp.Header.Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment") {
			t.Fatalf("%s served as %q / %q", id, resp.Header.Get("Content-Type"), resp.Header.Get("Content-Disposition"))
		}
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatal("nosniff missing")
		}
	}
}

func TestMediaValidationAuthAndMissing(t *testing.T) {
	_, ts, _ := testServer(t, &fakeBE{})
	h := map[string]string{"X-Gmsg-Token": testToken}
	for _, q := range []string{"m=&i=0", "m=png&i=-1", "m=png&i=99", "m=png&i=x", "m=a%20b&i=0"} {
		if resp, _ := do(t, "GET", ts.URL+"/api/media?"+q, h, ""); resp.StatusCode != 400 {
			t.Fatalf("%s: %d", q, resp.StatusCode)
		}
	}
	if resp, _ := do(t, "GET", ts.URL+"/api/media?m=nope&i=0", h, ""); resp.StatusCode != 404 {
		t.Fatalf("missing: %d", resp.StatusCode)
	}
	if resp, _ := do(t, "GET", ts.URL+"/api/media?m=png&i=0", nil, ""); resp.StatusCode != 401 {
		t.Fatalf("no token: %d", resp.StatusCode)
	}
}

func TestPendingMmsHasInlinePreviewAndFullSizeRequest(t *testing.T) {
	m := &gmproto.Message{MessageID: "m1", MessageInfo: []*gmproto.MessageInfo{
		{ActionMessageID: proto.String("part1"), Data: &gmproto.MessageInfo_MediaContent{MediaContent: &gmproto.MediaContent{
			MimeType: "image/jpeg", Size: 800000, MediaName: "a.jpg", MediaData: []byte("\xff\xd8\xff\xe0tiny")}}},
	}}
	v := msgFromMessage(m)
	if len(v.Media) != 1 || v.Media[0].Full || v.Media[0].Kind != "image" || !v.Media[0].Thumb {
		t.Fatalf("%+v", v.Media)
	}
	refs := mediaRefsOf(m)
	if len(refs) != 1 || refs[0].action != "part1" || len(refs[0].inline) == 0 {
		t.Fatalf("%+v", refs)
	}
	full := &gmproto.Message{MessageInfo: []*gmproto.MessageInfo{{Data: &gmproto.MessageInfo_MediaContent{MediaContent: &gmproto.MediaContent{MediaID: "X", MimeType: "image/jpeg"}}}}}
	if v := msgFromMessage(full); !v.Media[0].Full {
		t.Fatal("full media not flagged full")
	}
}

func TestFullSizeEndpoint(t *testing.T) {
	be := &fakeBE{}
	_, ts, host := testServer(t, be)
	post := func(body string, hdr map[string]string) int {
		resp, _ := do(t, "POST", ts.URL+"/api/fullsize", hdr, body)
		return resp.StatusCode
	}
	if c := post(`{"message_id":"pending","index":0}`, postHdr(host)); c != 200 || be.fullReqs != 1 {
		t.Fatalf("%d %d", c, be.fullReqs)
	}
	if c := post(`{"message_id":"unknown","index":0}`, postHdr(host)); c != 404 {
		t.Fatalf("unknown: %d", c)
	}
	for _, b := range []string{`{"message_id":"a b","index":0}`, `{"message_id":"pending","index":99}`, `{"message_id":"pending","index":-1}`, `{"message_id":"pending","index":0,"x":1}`, `nope`} {
		if c := post(b, postHdr(host)); c != 400 {
			t.Fatalf("%s: %d", b, c)
		}
	}
	bad := postHdr(host)
	bad["Origin"] = "http://evil.example"
	if c := post(`{"message_id":"pending","index":0}`, bad); c != 403 {
		t.Fatalf("origin: %d", c)
	}
	if c := post(`{"message_id":"pending","index":0}`, map[string]string{"Origin": "http://" + host, "Content-Type": "application/json"}); c != 401 {
		t.Fatalf("token: %d", c)
	}
}

func TestMediaViewsDescribeButNeverLeakKeys(t *testing.T) {
	m := &gmproto.Message{MessageInfo: []*gmproto.MessageInfo{
		{Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "look"}}},
		{Data: &gmproto.MessageInfo_MediaContent{MediaContent: &gmproto.MediaContent{MediaID: "SECRETID", MediaName: "../a/b.jpg", MimeType: "image/jpeg", Size: 10,
			DecryptionKey: []byte("SECRETKEY"), Dimensions: &gmproto.Dimensions{Width: 4, Height: 3}}}},
		{Data: &gmproto.MessageInfo_MediaContent{MediaContent: &gmproto.MediaContent{MediaID: "V", MediaName: "c.mp4", MimeType: "video/mp4", ThumbnailMediaID: "T", ThumbnailDecryptionKey: []byte("k")}}},
		{Data: &gmproto.MessageInfo_MediaContent{MediaContent: &gmproto.MediaContent{MediaID: "S", MimeType: "image/svg+xml"}}},
	}}
	v := msgFromMessage(m)
	if len(v.Media) != 3 || v.Media[0].Kind != "image" || v.Media[0].Name != "b.jpg" || v.Media[0].W != 4 || v.Media[1].Kind != "video" || !v.Media[1].Thumb || v.Media[2].Kind != "file" {
		t.Fatalf("%+v", v.Media)
	}
	b, _ := json.Marshal(v)
	if strings.Contains(string(b), "SECRET") || strings.Contains(string(b), "\"V\"") {
		t.Fatalf("leaked: %s", b)
	}
	if refs := mediaRefsOf(m); len(refs) != 3 || refs[0].id != "SECRETID" || refs[1].thumbID != "T" {
		t.Fatalf("%+v", refs)
	}
}

// ---- typing --------------------------------------------------------------------------------------------------------

func TestTypingEventReachesSubscribersWithItsOwnEventName(t *testing.T) {
	s, ts, _ := testServer(t, &fakeBE{})
	req, _ := http.NewRequest("GET", ts.URL+"/api/events", nil)
	req.Header.Set("X-Gmsg-Token", testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	rd := bufio.NewReader(resp.Body)
	if _, err := rd.ReadString('\n'); err != nil { // ": connected"
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	s.hub.publishTyping(typingView{ConversationID: "c1", Who: "Alice", Typing: true})
	var got string
	for i := 0; i < 4 && !strings.Contains(got, "typing"); i++ {
		line, err := rd.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		got += line
	}
	if !strings.Contains(got, "event: typing") {
		t.Fatalf("got %q", got)
	}
}

func TestNameForNumber(t *testing.T) {
	pp := people{"2": {name: "You", me: true, number: "+1"}, "3": {name: "Al", number: "+15550100"}}
	if pp.nameForNumber("+15550100") != "Al" || pp.nameForNumber("+1") != "" || pp.nameForNumber("") != "" {
		t.Fatal("lookup wrong")
	}
}

func TestMessagesAskForNAndReportMoreAndCapN(t *testing.T) {
	be := &fakeBE{more: true}
	_, _, host := testServer(t, be)
	h := map[string]string{"X-Gmsg-Token": testToken}
	resp, body := do(t, "GET", "http://"+host+"/api/messages?c=c1&n=180", h, "")
	if resp.StatusCode != 200 || !strings.Contains(body, `"more":true`) {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	do(t, "GET", "http://"+host+"/api/messages?c=c1&n=99999", h, "")
	do(t, "GET", "http://"+host+"/api/messages?c=c1", h, "")
	be.mu.Lock()
	defer be.mu.Unlock()
	if len(be.askedN) != 3 || be.askedN[0] != 180 || be.askedN[1] != webMaxMessages || be.askedN[2] != 50 {
		t.Fatalf("asked n = %v", be.askedN)
	}
}

func TestErrReasonKeepsTheCauseAndDropsURLs(t *testing.T) {
	inner := &url.Error{Op: "Post", URL: "https://example.invalid/rpc?key=SECRET", Err: errors.New("dial tcp: lookup example.invalid: no such host")}
	wrapped := fmt.Errorf("failed to send request: %w", inner)
	got := errReason(wrapped)
	if !strings.Contains(got, "no such host") || strings.Contains(got, "SECRET") || strings.Contains(got, "example.invalid/rpc") {
		t.Fatalf("%q", got)
	}
	if got := errReason(errors.New("see https://a.example/x?token=abc for details")); strings.Contains(got, "token=abc") || !strings.Contains(got, "<url>") {
		t.Fatalf("%q", got)
	}
	if got := errReason(errors.New(strings.Repeat("x", 500))); len(got) > 205 {
		t.Fatalf("not clipped: %d", len(got))
	}
	// sending never logs the text
	var buf bytes.Buffer
	old := os.Stderr
	r, wr, _ := os.Pipe()
	os.Stderr = wr
	logWebErr("send", errors.New("secret message text"))
	wr.Close()
	os.Stderr = old
	buf.ReadFrom(r)
	if strings.Contains(buf.String(), "secret message text") {
		t.Fatalf("send error text was logged: %q", buf.String())
	}
}

func TestContactsEndpointAndGroupNumbers(t *testing.T) {
	be := &fakeBE{}
	_, _, host := testServer(t, be)
	resp, body := do(t, "GET", "http://"+host+"/api/contacts", map[string]string{"X-Gmsg-Token": testToken}, "")
	if resp.StatusCode != 200 || !strings.Contains(body, `"Kim Doe"`) || !strings.Contains(body, `"top"`) || !strings.Contains(body, `"all"`) {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	if resp, _ := do(t, "GET", "http://"+host+"/api/contacts", nil, ""); resp.StatusCode != 401 {
		t.Fatalf("no token: %d", resp.StatusCode)
	}
	// a list of numbers starts a group; every item is validated
	for num, want := range map[string]int{"+14155550101,+14155550102": 200, "+14155550101, +14155550102 ,+14155550101": 200, "+14155550101,evil": 400, "+14155550101,": 400, ",": 400} {
		b, _ := json.Marshal(map[string]string{"number": num, "text": "hi"})
		r, out := do(t, "POST", "http://"+host+"/api/send", postHdr(host), string(b))
		if r.StatusCode != want {
			t.Errorf("number %q: want %d, got %d (%s)", num, want, r.StatusCode, out)
		}
	}
	if got := splitNumbers("+1415,+1858,+1415"); len(got) != 2 {
		t.Errorf("dedupe: %v", got)
	}
	many := make([]string, webMaxRecipients+1)
	for i := range many {
		many[i] = "+1415555" + string(rune('0'+i/10)) + string(rune('0'+i%10)) + "0"
	}
	if splitNumbers(strings.Join(many, ",")) != nil {
		t.Error("too many recipients accepted")
	}
}

func TestCanceledRequestsAreNotLogged(t *testing.T) {
	r, wr, _ := os.Pipe()
	old := os.Stderr
	os.Stderr = wr
	logWebErr("avatar", fmt.Errorf("Post: %w", context.Canceled))
	logWebErr("avatar", errors.New("boom"))
	wr.Close()
	os.Stderr = old
	var buf bytes.Buffer
	buf.ReadFrom(r)
	if strings.Contains(buf.String(), "canceled") || !strings.Contains(buf.String(), "boom") {
		t.Fatalf("log = %q", buf.String())
	}
}

func TestTombstoneMessagesAreSystemNotices(t *testing.T) {
	mk := func(st gmproto.MessageStatusType, text string) *gmproto.Message {
		return &gmproto.Message{MessageID: "1", ConversationID: "c", Timestamp: 1e6,
			MessageStatus: &gmproto.MessageStatus{Status: st},
			MessageInfo:   []*gmproto.MessageInfo{{Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: text}}}}}
	}
	if v := msgFromMessageIn(mk(gmproto.MessageStatusType_TOMBSTONE_PROTOCOL_SWITCH_TO_RCS, "RCS chat with Sam"), nil); !v.System || v.Text != "RCS chat with Sam" {
		t.Fatalf("%+v", v)
	}
	if v := msgFromMessageIn(mk(gmproto.MessageStatusType_OUTGOING_DELIVERED, "hi"), nil); v.System {
		t.Fatal("an ordinary message was flagged as a system notice")
	}
	// a notice is never a reaction, even if its text looks like one
	if v := msgFromMessageIn(mk(gmproto.MessageStatusType_TOMBSTONE_PARTICIPANT_JOINED, "😂 to “x”"), nil); v.Tapback {
		t.Fatal("tombstone treated as a tapback")
	}
}

func TestThemeScriptIsServedAndLinkedBeforeTheStylesheet(t *testing.T) {
	_, ts, _ := testServer(t, &fakeBE{})
	resp, body := do(t, "GET", ts.URL+"/theme.js", nil, "")
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/javascript") || !strings.Contains(body, "gmsg.theme") {
		t.Fatalf("%d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	idx, _ := webFS.ReadFile("web/index.html")
	i, j := strings.Index(string(idx), `src="/theme.js"`), strings.Index(string(idx), `href="/app.css"`)
	if i < 0 || j < 0 || i > j {
		t.Fatal("theme.js must load before the stylesheet so the page never flashes the wrong theme")
	}
}
