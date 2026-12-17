package main

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

func entry(unicode string, typ gmproto.EmojiType, pids ...string) *gmproto.ReactionEntry {
	return &gmproto.ReactionEntry{Data: &gmproto.ReactionData{Unicode: unicode, Type: typ}, ParticipantIDs: pids}
}

func TestNativeReactionsUseUnicodeThenTypeAndCountPeople(t *testing.T) {
	m := &gmproto.Message{Reactions: []*gmproto.ReactionEntry{
		entry("🎉", gmproto.EmojiType_CUSTOM, "2", "3"),
		entry("", gmproto.EmojiType_LOVE, "1"),
		entry("", gmproto.EmojiType_LAUGH, "4"),
		entry("😂", 0, "5"), // same emoji as LAUGH: merged
	}}
	pp := people{"1": {name: "Not Me", me: false}, "2": {name: "Ann", me: false}, "3": {name: "Bo", me: false}, "4": {name: "Cy", me: false}, "5": {name: "Di", me: false}, "9": {name: "Jake", me: true}}
	m.Reactions[1].ParticipantIDs = []string{"9"}
	got := reactionsFromMessage(m, pp)
	want := []reactionView{{"🎉", 2, false, []string{"Ann", "Bo"}, false}, {"❤️", 1, true, []string{"You"}, false}, {"😂", 2, false, []string{"Cy", "Di"}, false}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestUnknownCustomReactionStillShowsSomething(t *testing.T) {
	got := reactionsFromMessage(&gmproto.Message{Reactions: []*gmproto.ReactionEntry{entry("", gmproto.EmojiType_CUSTOM, "2")}}, nil)
	if len(got) != 1 || got[0].Emoji == "" {
		t.Fatalf("%+v", got)
	}
	if reactionsFromMessage(&gmproto.Message{}, nil) != nil {
		t.Fatal("expected nil")
	}
}

func TestParseTapbackForms(t *testing.T) {
	cases := []struct {
		text string
		want tapback
		ok   bool
	}{
		{`Loved “see you at 5”`, tapback{Emoji: "❤️", Target: "see you at 5"}, true},
		{`Liked "ok"`, tapback{Emoji: "👍", Target: "ok"}, true},
		{`Laughed at “that’s funny”`, tapback{Emoji: "😂", Target: "that’s funny"}, true},
		{`Emphasized “wow”`, tapback{Emoji: "‼️", Target: "wow"}, true},
		{`Reacted 😂 to “lol”`, tapback{Emoji: "😂", Target: "lol"}, true},
		{`Reacted with 🎉 to “we won”`, tapback{Emoji: "🎉", Target: "we won"}, true},
		{`Removed a heart from “see you at 5”`, tapback{Emoji: "❤️", Remove: true, Target: "see you at 5"}, true},
		{`Removed 😂 from “lol”`, tapback{Emoji: "😂", Remove: true, Target: "lol"}, true},
		{"\u200a\u200b😂\u200b to “\u200a Well that is a bad attitude, Grinchy \u200a”", tapback{Emoji: "😂", Target: "Well that is a bad attitude, Grinchy"}, true},
		{`😂 to “lol”`, tapback{Emoji: "😂", Target: "lol"}, true},
		{`❤️ to “see you at 5”`, tapback{Emoji: "❤️", Target: "see you at 5"}, true},
		{`Reacted 🤣 to a movie`, tapback{Emoji: "🤣", Media: "video"}, true},
		{`Loved a movie`, tapback{Emoji: "❤️", Media: "video"}, true},
		{`Laughed at an image`, tapback{Emoji: "😂", Media: "image"}, true},
		{`Removed a heart from a movie`, tapback{Emoji: "❤️", Remove: true, Media: "video"}, true},
		{"Replied to a message:\nLaughed at “Something store bought, come on!”", tapback{Emoji: "😂", Target: "Something store bought, come on!"}, true},
		{`Replied to a message:`, tapback{}, false},
		{`like to a video`, tapback{}, false},        // a word, not an emoji
		{`ok to “x”`, tapback{}, false},              // "ok" is not an emoji
		{`Reacted lol to “x”`, tapback{}, false},     // not an emoji
		{`Loved you so much`, tapback{}, false},      // no quoted target
		{`I Loved “this” movie`, tapback{}, false},   // must be the whole message
		{`Removed a cat from “x”`, tapback{}, false}, // unknown kind, not an emoji
	}
	for _, c := range cases {
		got, ok := parseTapback(c.text)
		if ok && got.Target != "" {
			got.Target = strings.TrimSpace(got.Target)
		}
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("%q: got %+v %v, want %+v %v", c.text, got, ok, c.want, c.ok)
		}
	}
}

func mv(id, dir, sender, text string, ms int64) msgView {
	return msgView{ID: id, Dir: dir, Sender: sender, Text: text, TimeMs: ms}
}

func TestFoldAttachesTapbackAndHidesTheNoiseMessage(t *testing.T) {
	ms := []msgView{
		mv("1", "out", "me", "see you at 5", 10),
		mv("2", "in", "Alice", `Loved “see you at 5”`, 20),
		mv("3", "in", "Alice", "great", 30),
	}
	got := foldTapbacks(ms)
	if len(got) != 2 || got[0].ID != "1" || got[1].ID != "3" {
		t.Fatalf("%+v", got)
	}
	if !reflect.DeepEqual(got[0].Reactions, []reactionView{{"❤️", 1, false, []string{"Alice"}, true}}) {
		t.Fatalf("%+v", got[0].Reactions)
	}
}

func TestFoldMineAndMultiplePeopleAndReplacement(t *testing.T) {
	ms := []msgView{
		mv("1", "in", "Alice", "dinner?", 10),
		mv("2", "out", "me", `Liked “dinner?”`, 20),
		mv("3", "in", "Bob", `Liked “dinner?”`, 30),
		mv("4", "in", "Bob", `Loved “dinner?”`, 40), // Bob switches: replaces his like
	}
	got := foldTapbacks(ms)
	if len(got) != 1 {
		t.Fatalf("%+v", got)
	}
	want := []reactionView{{"👍", 1, true, []string{"You"}, true}, {"❤️", 1, false, []string{"Bob"}, true}}
	if !reflect.DeepEqual(got[0].Reactions, want) {
		t.Fatalf("got %+v want %+v", got[0].Reactions, want)
	}
}

func TestFoldRemoval(t *testing.T) {
	ms := []msgView{
		mv("1", "in", "Alice", "hello", 10),
		mv("2", "out", "me", `Liked “hello”`, 20),
		mv("3", "out", "me", `Removed a like from “hello”`, 30),
	}
	got := foldTapbacks(ms)
	if len(got) != 1 || len(got[0].Reactions) != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestFoldTruncatedQuoteAndLatestMatchWins(t *testing.T) {
	long := "this is a really long message that iOS will truncate when it quotes it back to us in a reaction"
	ms := []msgView{
		mv("1", "in", "Alice", "ok", 10),
		mv("2", "out", "me", long, 20),
		mv("3", "in", "Alice", "ok", 30),
		mv("4", "in", "Alice", `Liked “this is a really long message that iOS will truncate when…”`, 40),
		mv("5", "out", "me", `Liked “ok”`, 50),
	}
	got := foldTapbacks(ms)
	if len(got) != 3 {
		t.Fatalf("%+v", got)
	}
	if len(got[1].Reactions) != 1 { // the long message got the like
		t.Fatalf("long: %+v", got[1].Reactions)
	}
	if len(got[0].Reactions) != 0 || len(got[2].Reactions) != 1 || !got[2].Reactions[0].Mine { // the later "ok" got mine
		t.Fatalf("ok: %+v / %+v", got[0].Reactions, got[2].Reactions)
	}
}

func TestFoldKeepsTapbackWithNoTargetVisible(t *testing.T) {
	ms := []msgView{mv("1", "in", "Alice", `Loved “something older than this window”`, 10)}
	got := foldTapbacks(ms)
	if len(got) != 1 || got[0].ID != "1" {
		t.Fatalf("orphan tapback was dropped: %+v", got)
	}
}

func TestFoldMergesWithNativeReactions(t *testing.T) {
	first := mv("1", "in", "Alice", "party", 10)
	first.Reactions = []reactionView{{"❤️", 1, false, []string{"Cy"}, false}}
	ms := []msgView{first, mv("2", "out", "me", `Loved “party”`, 20)}
	got := foldTapbacks(ms)
	if len(got) != 1 || !reflect.DeepEqual(got[0].Reactions, []reactionView{{"❤️", 2, true, []string{"Cy", "You"}, false}}) {
		t.Fatalf("%+v", got)
	}
}

func TestFoldNeverTouchesOrdinaryMessages(t *testing.T) {
	ms := []msgView{mv("1", "in", "A", "Loved the movie", 1), mv("2", "out", "me", "ok", 2)}
	got := foldTapbacks(ms)
	if !reflect.DeepEqual(got, ms) {
		t.Fatalf("%+v", got)
	}
}

func TestMsgFromMessageFlagsTapbackAndCarriesReactions(t *testing.T) {
	m := &gmproto.Message{MessageID: "m1", MessageInfo: []*gmproto.MessageInfo{{Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: `Loved “x”`}}}},
		Reactions: []*gmproto.ReactionEntry{entry("👍", 0, "2")}}
	v := msgFromMessage(m)
	if !v.Tapback || len(v.Reactions) != 1 {
		t.Fatalf("%+v", v)
	}
}

func TestFaviconIsServedAndCSPAllowsOnlySelfImages(t *testing.T) {
	_, ts, _ := testServer(t, &fakeBE{})
	for _, p := range []string{"/favicon.png", "/favicon-unread.png"} {
		r, b := do(t, "GET", ts.URL+p, nil, "")
		if r.StatusCode != 200 || r.Header.Get("Content-Type") != "image/png" || !strings.HasPrefix(b, "\x89PNG") {
			t.Fatalf("%s: %d %s", p, r.StatusCode, r.Header.Get("Content-Type"))
		}
	}
	resp, _ := do(t, "GET", ts.URL+"/favicon.png", nil, "")
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "img-src 'self'") || strings.Contains(csp, "data:") || strings.Contains(csp, "unsafe-inline") {
		t.Fatalf("csp %q", csp)
	}
	idx, _ := webFS.ReadFile("web/index.html")
	if !strings.Contains(string(idx), `href="/favicon.png"`) {
		t.Fatal("index.html does not link the favicon")
	}
}

// ---- reaction sending ------------------------------------------------------------------------------------------

type reactCall struct{ conv, msg, emoji, action string }

var reactCalls []reactCall

func (f *fakeBE) SendReaction(ctx context.Context, convID, messageID, emoji, action string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	reactCalls = append(reactCalls, reactCall{convID, messageID, emoji, action})
	return nil
}

func TestReactEndpointSendsAndValidates(t *testing.T) {
	reactCalls = nil
	_, ts, host := testServer(t, &fakeBE{})
	ok := `{"conversation_id":"c1","message_id":"m-1_x","emoji":"👍","action":"add"}`
	if resp, body := do(t, "POST", ts.URL+"/api/react", postHdr(host), ok); resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	if len(reactCalls) != 1 || reactCalls[0] != (reactCall{"c1", "m-1_x", "👍", "add"}) {
		t.Fatalf("%+v", reactCalls)
	}
	for _, act := range []string{"switch", "remove"} {
		body := strings.Replace(ok, `"add"`, `"`+act+`"`, 1)
		if resp, _ := do(t, "POST", ts.URL+"/api/react", postHdr(host), body); resp.StatusCode != 200 {
			t.Fatalf("%s: %d", act, resp.StatusCode)
		}
	}
	bad := map[string]string{
		"ascii emoji":    `{"conversation_id":"c1","message_id":"m1","emoji":"x","action":"add"}`,
		"digit emoji":    `{"conversation_id":"c1","message_id":"m1","emoji":"1","action":"add"}`,
		"text emoji":     `{"conversation_id":"c1","message_id":"m1","emoji":"👍 hi","action":"add"}`,
		"empty emoji":    `{"conversation_id":"c1","message_id":"m1","emoji":"","action":"add"}`,
		"huge emoji":     `{"conversation_id":"c1","message_id":"m1","emoji":"` + strings.Repeat("👍", 20) + `","action":"add"}`,
		"bad action":     `{"conversation_id":"c1","message_id":"m1","emoji":"👍","action":"delete"}`,
		"no action":      `{"conversation_id":"c1","message_id":"m1","emoji":"👍"}`,
		"bad conv":       `{"conversation_id":"c 1","message_id":"m1","emoji":"👍","action":"add"}`,
		"bad message id": `{"conversation_id":"c1","message_id":"m 1;","emoji":"👍","action":"add"}`,
		"empty message":  `{"conversation_id":"c1","message_id":"","emoji":"👍","action":"add"}`,
		"unknown field":  `{"conversation_id":"c1","message_id":"m1","emoji":"👍","action":"add","x":1}`,
	}
	before := len(reactCalls)
	for name, body := range bad {
		if resp, _ := do(t, "POST", ts.URL+"/api/react", postHdr(host), body); resp.StatusCode != 400 {
			t.Errorf("%s: got %d, want 400", name, resp.StatusCode)
		}
	}
	if len(reactCalls) != before {
		t.Fatal("an invalid reaction reached the backend")
	}
}

func TestReactUsesTheSameGuardsAsSend(t *testing.T) {
	reactCalls = nil
	_, ts, host := testServer(t, &fakeBE{})
	body := `{"conversation_id":"c1","message_id":"m1","emoji":"👍","action":"add"}`
	h := postHdr(host)
	h["X-Gmsg-Token"] = "nope"
	if resp, _ := do(t, "POST", ts.URL+"/api/react", h, body); resp.StatusCode != 401 {
		t.Fatalf("token: %d", resp.StatusCode)
	}
	h = postHdr(host)
	h["Origin"] = "http://evil.example.com"
	if resp, _ := do(t, "POST", ts.URL+"/api/react", h, body); resp.StatusCode != 403 {
		t.Fatalf("origin: %d", resp.StatusCode)
	}
	h = postHdr(host)
	h["Content-Type"] = "text/plain"
	if resp, _ := do(t, "POST", ts.URL+"/api/react", h, body); resp.StatusCode != 415 {
		t.Fatalf("content type: %d", resp.StatusCode)
	}
	if resp, _ := do(t, "GET", ts.URL+"/api/react", map[string]string{"X-Gmsg-Token": testToken}, ""); resp.StatusCode != 405 {
		t.Fatalf("GET: %d", resp.StatusCode)
	}
	if len(reactCalls) != 0 {
		t.Fatal("a guarded request reached the backend")
	}
}

func TestReactIsRateLimitedSeparatelyFromSends(t *testing.T) {
	reactCalls = nil
	s, ts, host := testServer(t, &fakeBE{})
	now := time.Now()
	s.now = func() time.Time { return now }
	body := `{"conversation_id":"c1","message_id":"m1","emoji":"👍","action":"add"}`
	for i := 0; i < webReactsPerMinute; i++ {
		if resp, _ := do(t, "POST", ts.URL+"/api/react", postHdr(host), body); resp.StatusCode != 200 {
			t.Fatalf("react %d: %d", i, resp.StatusCode)
		}
	}
	if resp, _ := do(t, "POST", ts.URL+"/api/react", postHdr(host), body); resp.StatusCode != 429 {
		t.Fatalf("want 429, got %d", resp.StatusCode)
	}
	// sending is a separate budget and still works
	if resp, _ := do(t, "POST", ts.URL+"/api/send", postHdr(host), `{"conversation_id":"c1","text":"hi"}`); resp.StatusCode != 200 {
		t.Fatalf("send blocked by the reaction limit: %d", resp.StatusCode)
	}
}

func TestReactFailureIsReportedWithoutLeakingDetails(t *testing.T) {
	_, ts, host := testServer(t, &fakeBE{err: errors.New("boom: secret detail")})
	resp, body := do(t, "POST", ts.URL+"/api/react", postHdr(host), `{"conversation_id":"c1","message_id":"m1","emoji":"👍","action":"add"}`)
	if resp.StatusCode != 502 || strings.Contains(body, "secret") {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
}

func TestBuildReactionRequest(t *testing.T) {
	c := &gmproto.Conversation{ConversationID: "c1"}
	r := buildReactionRequest(c, "m9", "😂", gmproto.SendReactionRequest_SWITCH)
	if r.MessageID != "m9" || r.Action != gmproto.SendReactionRequest_SWITCH || r.ReactionData.GetUnicode() != "😂" ||
		r.ReactionData.GetType() != gmproto.EmojiType_LAUGH {
		t.Fatalf("%+v", r)
	}
}

func TestPeopleFromConversationFindsMeNotAssumingID1(t *testing.T) {
	c := &gmproto.Conversation{
		DefaultOutgoingID: "2",
		Participants: []*gmproto.Participant{
			{ID: &gmproto.SmallInfo{ParticipantID: "2"}, IsMe: true},
			{ID: &gmproto.SmallInfo{ParticipantID: "1", Number: "+15550100"}, FirstName: "Al"},
			{ID: &gmproto.SmallInfo{ParticipantID: "37"}, FullName: "Alice Z"},
		},
	}
	pp := peopleFromConversation(c)
	if n, me := pp.label("2"); !me || n != "You" {
		t.Fatalf("2 -> %q %v", n, me)
	}
	if n, me := pp.label("1"); me || n != "Al" {
		t.Fatalf("1 -> %q %v (id 1 must not be treated as me)", n, me)
	}
	if n, me := pp.label("37"); me || n != "Alice Z" {
		t.Fatalf("37 -> %q %v", n, me)
	}
	if n, me := pp.label("99"); me || n != "Someone" {
		t.Fatalf("99 -> %q %v", n, me)
	}
	m := &gmproto.Message{Reactions: []*gmproto.ReactionEntry{entry("👍", 0, "2", "37")}}
	got := reactionsFromMessage(m, pp)
	if len(got) != 1 || !got[0].Mine || got[0].Count != 2 || !reflect.DeepEqual(got[0].By, []string{"You", "Alice Z"}) {
		t.Fatalf("%+v", got)
	}
	// without a participant list nothing is claimed as mine
	if g := reactionsFromMessage(m, nil); g[0].Mine {
		t.Fatalf("%+v", g)
	}
}

func TestConvViewFlagsReactionAsLatest(t *testing.T) {
	if tb, ok := parseTapback(`Loved “see you at 5”`); !ok || tb.Emoji == "" || tb.Remove {
		t.Fatalf("%+v %v", tb, ok)
	}
	if _, ok := parseTapback("see you at 5"); ok {
		t.Fatal("plain text flagged as a reaction")
	}
}

func TestMediaReactionsAreParsedAndFoldedOntoTheImageAbove(t *testing.T) {
	for _, txt := range []string{" ​❤️​ to a photo ", "Reacted ❤️ to an image", "❤️ to a photo"} {
		tb, ok := parseTapback(txt)
		if !ok || tb.Emoji != "❤️" || tb.Media != "image" || tb.Remove {
			t.Fatalf("%q -> %+v %v", txt, tb, ok)
		}
	}
	if tb, ok := parseTapback(" ​😂​ to a video "); !ok || tb.Media != "video" || tb.Emoji != "😂" {
		t.Fatalf("%+v %v", tb, ok)
	}
	if tb, ok := parseTapback("Removed ❤️ from a photo"); !ok || !tb.Remove || tb.Media != "image" {
		t.Fatalf("%+v %v", tb, ok)
	}
	for _, no := range []string{"I'm going to a photo", "lol to a photo", "thanks to a friend", "me to a video call"} {
		if _, ok := parseTapback(no); ok {
			t.Errorf("%q parsed as a reaction", no)
		}
	}
	img := mv("1", "in", "Alice", "", 10)
	img.Media = []mediaView{{Kind: "image"}}
	vid := mv("2", "in", "Alice", "", 15)
	vid.Media = []mediaView{{Kind: "video"}}
	ms := []msgView{img, vid, mv("3", "in", "Kim", " ​❤️​ to a photo ", 20), mv("4", "out", "me", "Reacted 😂 to a video", 30), mv("5", "in", "Bob", "ok", 40)}
	got := foldTapbacks(ms)
	if len(got) != 3 || got[0].ID != "1" || got[1].ID != "2" || got[2].ID != "5" {
		t.Fatalf("%+v", got)
	}
	if r := got[0].Reactions; len(r) != 1 || r[0].Emoji != "❤️" || !reflect.DeepEqual(r[0].By, []string{"Kim"}) {
		t.Fatalf("photo reactions %+v", r)
	}
	if r := got[1].Reactions; len(r) != 1 || r[0].Emoji != "😂" || !r[0].Mine {
		t.Fatalf("video reactions %+v", r)
	}
	// no attachment above: stays an ordinary message
	if g := foldTapbacks([]msgView{mv("1", "in", "A", "hello", 1), mv("2", "in", "B", "❤️ to a photo", 2)}); len(g) != 2 {
		t.Fatalf("orphan folded: %+v", g)
	}
}

func TestGoogleStyleEmojiToQuoteIsFoldedOntoItsMessage(t *testing.T) {
	ms := []msgView{
		mv("1", "in", "Alex Smith", "Well that is a bad attitude, Grinchy", 10),
		mv("2", "in", "Rae", "unrelated", 20),
		mv("3", "in", "Pat Doe", "\u200a\u200b😂\u200b to “\u200a Well that is a bad attitude, Grinchy \u200a”", 30),
		mv("4", "in", "Rae", "later", 40),
	}
	got := foldTapbacks(ms)
	if len(got) != 3 || got[0].ID != "1" || got[1].ID != "2" || got[2].ID != "4" {
		t.Fatalf("reaction message was not folded away: %+v", got)
	}
	if !reflect.DeepEqual(got[0].Reactions, []reactionView{{"😂", 1, false, []string{"Pat Doe"}, true}}) {
		t.Fatalf("reaction not on its message: %+v", got[0].Reactions)
	}
}

func TestIPhoneStyleMovieAndReplyWrappedReactionsFold(t *testing.T) {
	ms := []msgView{
		mv("1", "in", "Bo", "Something store bought, come on!", 10),
		{ID: "2", Dir: "in", Sender: "Dave", TimeMs: 20, Media: []mediaView{{Kind: "video"}}},
		mv("3", "in", "Bo", "Reacted 🤣 to a movie", 30),
		mv("4", "in", "Pat", "Loved a movie", 35),
		mv("5", "in", "Cal", "Laughed at “Something store bought, come on!”", 40), // reply header is stripped upstream
		mv("6", "in", "Dave", "later", 50),
	}
	got := foldTapbacks(ms)
	if len(got) != 3 || got[0].ID != "1" || got[1].ID != "2" || got[2].ID != "6" {
		t.Fatalf("not folded: %+v", got)
	}
	if len(got[1].Reactions) != 2 {
		t.Fatalf("video should carry both movie reactions: %+v", got[1].Reactions)
	}
	if !reflect.DeepEqual(got[0].Reactions, []reactionView{{"😂", 1, false, []string{"Cal"}, true}}) {
		t.Fatalf("quote reaction misplaced: %+v", got[0].Reactions)
	}
}

func TestReplyHeaderIsStrippedAndFlagged(t *testing.T) {
	if b, ok := stripReplyHeader("Replied to a message:\nWhat are you bringing?"); !ok || b != "What are you bringing?" {
		t.Fatalf("%q %v", b, ok)
	}
	if b, ok := stripReplyHeader("Replied to a message:"); !ok || b != "" {
		t.Fatalf("%q %v", b, ok)
	}
	if _, ok := stripReplyHeader("I replied to a message: yes"); ok {
		t.Fatal("header must be at the start")
	}
}

// ---- regressions from the adversarial review (the hostile-thread bound is loose because -race is ~15x slower; plain it takes ~0.3 s, it took 138 s before) ---------------------------------------------------------------------

func TestPlainTrailingPeriodIsNotAnEllipsis(t *testing.T) {
	ms := []msgView{mv("1", "in", "A", "Thanks.", 10), mv("2", "in", "A", "Thanks for coming", 20), mv("3", "in", "B", "Loved “Thanks.”", 30)}
	got := foldTapbacks(ms)
	if len(got) != 2 || len(got[0].Reactions) != 1 || len(got[1].Reactions) != 0 {
		t.Fatalf("the reaction must land on the exact message: %+v", got)
	}
}

func TestShortTruncatedQuoteCannotGrabAnUnrelatedMessage(t *testing.T) {
	ms := []msgView{mv("1", "in", "A", "okay then, see you at the gate tomorrow", 10), mv("2", "in", "B", "Liked “o…”", 20)}
	got := foldTapbacks(ms)
	if len(got) != 2 || len(got[0].Reactions) != 0 {
		t.Fatalf("a 1-character prefix must not match: %+v", got)
	}
	// a real truncation (long enough, ends with an ellipsis) still folds
	ms = []msgView{mv("1", "in", "A", "okay then, see you at the gate tomorrow", 10), mv("2", "in", "B", "Liked “okay then, see you…”", 20)}
	if got := foldTapbacks(ms); len(got) != 1 || len(got[0].Reactions) != 1 {
		t.Fatalf("truncated quote should fold: %+v", got)
	}
}

func TestReactorsAreToldApartBySenderIDNotName(t *testing.T) {
	a := mv("2", "in", "Sam", "Liked “see you at 5”", 20)
	a.SenderID = "p1"
	b := mv("3", "in", "Sam", "Disliked “see you at 5”", 30)
	b.SenderID = "p2"
	got := foldTapbacks([]msgView{mv("1", "out", "me", "see you at 5", 10), a, b})
	if len(got) != 1 || len(got[0].Reactions) != 2 {
		t.Fatalf("two different people named Sam must both keep their reaction: %+v", got[0].Reactions)
	}
}

func TestHeartWithoutVariationSelectorIsRemovedByRemovedAHeart(t *testing.T) {
	ms := []msgView{mv("1", "out", "me", "see you at 5", 10), mv("2", "in", "A", "❤ to “see you at 5”", 20), mv("3", "in", "A", "Removed a heart from “see you at 5”", 30)}
	got := foldTapbacks(ms)
	if len(got) != 1 || len(got[0].Reactions) != 0 {
		t.Fatalf("the heart should be gone: %+v", got)
	}
}

func TestFoldingAHostileThreadStaysFast(t *testing.T) {
	var ms []msgView
	for i := 0; i < 1000; i++ {
		ms = append(ms, mv(fmt.Sprint(i), "in", "Spam", "Loved “"+strings.Repeat("x", 4000)+fmt.Sprint(i)+"”", int64(i)))
	}
	start := time.Now()
	foldTapbacks(ms)
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("folding 1000 orphan reactions took %v", d)
	}
}
