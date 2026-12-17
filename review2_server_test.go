package main

// Regression tests for the second-round server findings.

import (
	"errors"
	"fmt"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestEveryAPIResponseIsNoStoreAndNeverPrivateCacheable(t *testing.T) {
	be := &fakeBE{}
	_, _, host := testServer(t, be)
	h := map[string]string{"X-Gmsg-Token": testToken}
	for _, p := range []string{"/api/conversations", "/api/messages?c=c1", "/api/contacts", "/api/avatar?p=p1", "/api/media?m=m1&i=0", "/api/gifs", "/api/config"} {
		resp, _ := do(t, "GET", "http://"+host+p, h, "")
		cc := resp.Header.Get("Cache-Control")
		if !strings.Contains(cc, "no-store") || strings.Contains(cc, "max-age") || strings.Contains(cc, "private") {
			t.Errorf("%s: Cache-Control %q (private data must never reach the browser's disk cache)", p, cc)
		}
	}
}

func TestAStrangerNamedMeCannotBeMistakenForYouOrDeleteYourReaction(t *testing.T) {
	mine := mv("2", "out", "me", "Loved “see you at 5”", 20)
	stranger := mv("3", "in", "me", "Removed a heart from “see you at 5”", 30)
	stranger.SenderID = "p9"
	got := foldTapbacks([]msgView{mv("1", "in", "A", "see you at 5", 10), mine, stranger})
	if len(got) != 1 || len(got[0].Reactions) != 1 || !got[0].Reactions[0].Mine {
		t.Fatalf("my reaction was removed by someone who calls themselves me: %+v", got)
	}
	// and an incoming reaction from that stranger is not shown as mine
	react := mv("2", "in", "me", "Liked “see you at 5”", 20)
	react.SenderID = "p9"
	got = foldTapbacks([]msgView{mv("1", "out", "me", "see you at 5", 10), react})
	if len(got) != 1 || len(got[0].Reactions) != 1 || got[0].Reactions[0].Mine {
		t.Fatalf("a stranger's reaction was shown as mine: %+v", got[0].Reactions)
	}
}

func TestInvalidUploadsAreCountedAndARefusedSendDoesNotSpendTheUploadBudget(t *testing.T) {
	be := &fakeBE{}
	s, _, host := testServer(t, be)
	bad := []upPart{{"file", "x.jpg", "<html>"}}
	got429 := false
	for i := 0; i < webUploadAttemptsPerMinute+5; i++ {
		resp, _ := postMedia(t, host, nil, map[string]string{"conversation_id": "c1"}, bad)
		if resp.StatusCode == 429 {
			got429 = true
		}
	}
	if !got429 {
		t.Fatal("a flood of invalid uploads was never throttled")
	}
	// a refused send must not use up upload slots
	be2 := &fakeBE{}
	s2, _, host2 := testServer(t, be2)
	for i := 0; i < webSendsPerMinute-1; i++ {
		s2.allow(&s2.sends, webSendsPerMinute)
	}
	two := []upPart{{"file", "a.png", string(pngBytes)}, {"file", "b.png", string(pngBytes)}}
	for i := 0; i < 3; i++ {
		if resp, _ := postMedia(t, host2, nil, map[string]string{"conversation_id": "c1"}, two); resp.StatusCode != 429 {
			t.Fatalf("expected the send budget to refuse, got %d", resp.StatusCode)
		}
	}
	if n := len(s2.uploads); n != 0 {
		t.Fatalf("%d upload slots were spent by refused sends", n)
	}
	_ = s
}

func TestUploadMagicBytesAreChecked(t *testing.T) {
	exe := []byte("MZ\x90\x00\x03\x00\x00\x00\x04\x00\x00\x00")
	for _, name := range []string{"x.heic", "x.doc", "x.mp4", "x.docx", "x.ogg", "x.wav"} {
		if _, err := checkUpload(name, exe); err == nil {
			t.Errorf("%s: an executable was accepted", name)
		}
	}
	heic := append([]byte{0, 0, 0, 0x18, 'f', 't', 'y', 'p', 'h', 'e', 'i', 'c'}, make([]byte, 20)...)
	ole := append([]byte("\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1"), make([]byte, 20)...)
	for name, data := range map[string][]byte{"a.heic": heic, "a.mp4": heic, "a.doc": ole} {
		if _, err := checkUpload(name, data); err != nil {
			t.Errorf("%s with a real signature was refused: %v", name, err)
		}
	}
	if f, err := checkUpload(".jpg", jpegBytes); err != nil || f.Name != "attachment.jpg" {
		t.Errorf("a file named just .jpg: %+v %v", f, err)
	}
}

func TestPreviewImagePermissionIsNotReplacedByALaterMessage(t *testing.T) {
	p := newPreviewer()
	p.allowImage("https://example.com/page", "https://example.com/first.png")
	p.allowImage("https://example.com/page", "https://evil.example/swap.png")
	if got := p.images["https://example.com/page"]; got != "https://example.com/first.png" {
		t.Fatalf("image permission was replaced: %s", got)
	}
}

func TestWebhookErrorsNeverShowTheURLsToken(t *testing.T) {
	err := &url.Error{Op: "Post", URL: "https://hooks.example/path?token=SECRET123", Err: errors.New("connection refused")}
	if got := errReason(fmt.Errorf("attempt 3: %w", err)); strings.Contains(got, "SECRET123") {
		t.Fatalf("%q", got)
	}
}

var _ = http.StatusOK

func TestKeychainServiceNamesAreRestricted(t *testing.T) {
	for s, want := range map[string]bool{"gmsg": true, "gmsg-test.1_x": true, "a b": false, "a\nadd-generic-password": false, `a"b`: false, "": false} {
		if serviceNameRe.MatchString(s) != want {
			t.Errorf("%q: want %v", s, want)
		}
	}
}

func TestNativeReplyNamesItsTarget(t *testing.T) {
	m := &gmproto.Message{MessageID: "r1", ConversationID: "c1", ReplyMessage: &gmproto.ReplyMessage{MessageID: "orig"}}
	if v := msgFromMessage(m); !v.Reply || v.ReplyTo != "orig" {
		t.Fatalf("%+v", v)
	}
	if v := msgFromMessage(&gmproto.Message{MessageID: "x", ReplyMessage: &gmproto.ReplyMessage{MessageID: "x"}}); v.Reply {
		t.Fatal("a message cannot reply to itself")
	}
}
