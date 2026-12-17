package main

// Browser-level regression tests for races found in the adversarial review. They drive the real page in headless Chrome
// against the fake backend, so they are opt-in: GMSG_CHROME_TEST=1 go test -run TestBrowser -v .

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

func browserPage(t *testing.T, be *fakeBE) (context.Context, string) {
	t.Helper()
	if os.Getenv("GMSG_CHROME_TEST") == "" {
		t.Skip("set GMSG_CHROME_TEST=1 to run")
	}
	chrome, err := chromePath()
	if err != nil {
		t.Skip(err)
	}
	_, _, host := testServer(t, be)
	alloc, cancelA := chromedp.NewExecAllocator(context.Background(), chromedp.ExecPath(chrome), chromedp.UserDataDir(t.TempDir()),
		chromedp.Flag("headless", true), chromedp.Flag("no-first-run", true))
	t.Cleanup(cancelA)
	ctx, cancel := chromedp.NewContext(alloc)
	t.Cleanup(cancel)
	ctx, cancelT := context.WithTimeout(ctx, 90*time.Second)
	t.Cleanup(cancelT)
	if _, err := chromedp.Run(ctx, chromedp.Navigate("http://"+host+"/#"+testToken)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
	return ctx, host
}

func js(t *testing.T, ctx context.Context, code string) string {
	t.Helper()
	out, err := chromedp.Run(ctx, chromedp.Evaluate[string](code))
	if err != nil {
		t.Fatalf("js: %v\n%s", err, code)
	}
	return out
}

const pickConv = `(function(n){var l=[].slice.call(document.querySelectorAll('#convs li')).find(function(x){return x.textContent.indexOf(n)>=0});l.click();return 'ok'})`
const typeText = `(function(s){var t=document.getElementById('text');t.value=s;t.dispatchEvent(new Event('input'));return 'ok'})`
const pressEnter = `(function(){var t=document.getElementById('text');t.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true}));return 'ok'})()`

func TestBrowserEnterTwiceSendsOnce(t *testing.T) {
	be := &fakeBE{delay: 1500 * time.Millisecond}
	ctx, _ := browserPage(t, be)
	js(t, ctx, pickConv+`('Alice')`)
	time.Sleep(500 * time.Millisecond)
	js(t, ctx, typeText+`('hello once')`)
	js(t, ctx, pressEnter)
	time.Sleep(200 * time.Millisecond)
	js(t, ctx, pressEnter)
	time.Sleep(3500 * time.Millisecond)
	be.mu.Lock()
	defer be.mu.Unlock()
	if len(be.sentConv) != 1 {
		t.Fatalf("Enter pressed twice sent %d messages: %v", len(be.sentConv), be.sentConv)
	}
}

func TestBrowserSlowSendNeverTouchesAnotherThreadsComposer(t *testing.T) {
	be := &fakeBE{delay: 1500 * time.Millisecond, extraConv: true}
	ctx, _ := browserPage(t, be)
	js(t, ctx, pickConv+`('Alice')`)
	time.Sleep(400 * time.Millisecond)
	js(t, ctx, typeText+`('to alice')`)
	js(t, ctx, pressEnter)
	js(t, ctx, pickConv+`('Bob')`) // moves on while the send is in flight
	time.Sleep(300 * time.Millisecond)
	js(t, ctx, typeText+`('half typed for bob')`)
	time.Sleep(3000 * time.Millisecond) // the send completes
	if got := js(t, ctx, `document.getElementById('text').value`); got != "half typed for bob" {
		t.Fatalf("Bob's composer was wiped or overwritten: %q", got)
	}
	if got := js(t, ctx, `document.getElementById('err').hidden ? 'none' : document.getElementById('err').textContent`); got != "none" {
		t.Fatalf("a successful send showed an error: %q", got)
	}
	// Alice's draft was sent, so it must not come back
	js(t, ctx, pickConv+`('Alice')`)
	if got := js(t, ctx, `document.getElementById('text').value`); got != "" {
		t.Fatalf("Alice's sent text came back: %q", got)
	}
}

func TestBrowserStartChatWhileSendingDoesNotReportAFalseError(t *testing.T) {
	be := &fakeBE{delay: 1500 * time.Millisecond}
	ctx, _ := browserPage(t, be)
	js(t, ctx, pickConv+`('Alice')`)
	time.Sleep(400 * time.Millisecond)
	js(t, ctx, typeText+`('hi there')`)
	js(t, ctx, pressEnter)
	js(t, ctx, `document.getElementById('new').click();'ok'`)
	time.Sleep(3000 * time.Millisecond)
	if got := js(t, ctx, `document.getElementById('err').hidden ? 'none' : document.getElementById('err').textContent`); got != "none" {
		t.Fatalf("a send that succeeded reported an error: %q", got)
	}
	be.mu.Lock()
	defer be.mu.Unlock()
	if len(be.sentConv) != 1 {
		t.Fatalf("sent %v", be.sentConv)
	}
}

func TestBrowserDraftStaysWithItsConversation(t *testing.T) {
	be := &fakeBE{extraConv: true}
	ctx, _ := browserPage(t, be)
	js(t, ctx, pickConv+`('Alice')`)
	time.Sleep(300 * time.Millisecond)
	js(t, ctx, typeText+`('private note for alice')`)
	js(t, ctx, pickConv+`('Bob')`)
	if got := js(t, ctx, `document.getElementById('text').value`); got != "" {
		t.Fatalf("Alice's draft followed into Bob's thread: %q", got)
	}
	js(t, ctx, pickConv+`('Alice')`)
	if got := js(t, ctx, `document.getElementById('text').value`); got != "private note for alice" {
		t.Fatalf("Alice's draft was lost: %q", got)
	}
}

func TestBrowserSeenMapSurvivesReload(t *testing.T) {
	be := &fakeBE{unread: true}
	ctx, _ := browserPage(t, be)
	js(t, ctx, `localStorage.setItem('gmsg.seen', JSON.stringify({c1: 99}));'ok'`)
	js(t, ctx, `setTimeout(function(){location.reload()}, 10); 'ok'`)
	time.Sleep(2500 * time.Millisecond)
	if got := js(t, ctx, `document.querySelectorAll('#convs li.unread').length + '|' + document.title`); !strings.HasPrefix(got, "0|") {
		t.Fatalf("a thread that was already looked at shows unread after a reload: %q", got)
	}
}

func TestBrowserRepliesShowTheMessageTheyAnswerAbove(t *testing.T) {
	be := &fakeBE{msgs: []msgView{
		{ID: "m4", Dir: "in", Sender: "Alice", SenderID: "p1", Text: "native answer", TimeMs: 40, Reply: true, ReplyTo: "m1"},
		{ID: "m3", Dir: "in", Sender: "Alice", SenderID: "p1", Text: "iphone answer", TimeMs: 30, Reply: true},
		{ID: "m2", Dir: "out", Text: "my question", TimeMs: 20},
		{ID: "m1", Dir: "in", Sender: "Alice", SenderID: "p1", Text: "the original", TimeMs: 10},
	}}
	ctx, _ := browserPage(t, be)
	js(t, ctx, pickConv+`('Alice')`)
	time.Sleep(1500 * time.Millisecond)
	got := js(t, ctx, `[].map.call(document.querySelectorAll('.msg .reply-quote'), function(q){return q.closest('.msg').dataset.id+':'+q.textContent}).join('|')`)
	for _, want := range []string{"m4:↩ Replied to Alicethe original"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %q", want, got)
		}
	}
	if strings.Contains(got, "m3:") { // an iPhone reply names no target: never guess one
		t.Fatalf("an iPhone reply got a guessed quote: %q", got)
	}
	if tag := js(t, ctx, `document.querySelector('.msg[data-id="m3"] .reply-tag').textContent`); tag != "↩ Replied to a message" {
		t.Fatalf("plain tag missing: %q", tag)
	}
}
