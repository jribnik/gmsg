package main

// Reactions: show each emoji on the message it belongs to.
//
// Native reactions (Google Messages / RCS) arrive on the target message as `reactions` entries. Reactions from
// phones that only speak SMS (iPhone tapbacks, Google's SMS fallback) arrive as separate plain-text messages such as
// `Loved “see you at 5”` or `Reacted 😂 to “see you at 5”`; foldTapbacks attaches those to their target and hides
// the noise message. A tapback with no matching target in the window is left visible rather than lost.

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

var emojiByType = map[gmproto.EmojiType]string{
	gmproto.EmojiType_LIKE:         "👍",
	gmproto.EmojiType_LOVE:         "❤️",
	gmproto.EmojiType_LAUGH:        "😂",
	gmproto.EmojiType_SURPRISED:    "😮",
	gmproto.EmojiType_SAD:          "😢",
	gmproto.EmojiType_ANGRY:        "😠",
	gmproto.EmojiType_DISLIKE:      "👎",
	gmproto.EmojiType_QUESTIONING:  "❓",
	gmproto.EmojiType_CRYING_FACE:  "😭",
	gmproto.EmojiType_POUTING_FACE: "😡",
	gmproto.EmojiType_RED_HEART:    "❤️",
}

// A participant id is only meaningful inside one conversation: the phone's own user is NOT a fixed id (it was "2" in
// every conversation checked on the real phone; "1" is what some message fields use), so "me" comes from the
// conversation's participant list (IsMe).
type person struct {
	name   string
	me     bool
	number string
}

type people map[string]person

func peopleFromConversation(c *gmproto.Conversation) people {
	pp := people{}
	for _, p := range c.GetParticipants() {
		id := p.GetID().GetParticipantID()
		if id == "" {
			continue
		}
		name := p.GetFullName()
		for _, alt := range []string{p.GetFirstName(), p.GetFormattedNumber(), p.GetID().GetNumber()} {
			if name == "" {
				name = alt
			}
		}
		pp[id] = person{name: name, me: p.GetIsMe(), number: p.GetID().GetNumber()}
	}
	if id := c.GetDefaultOutgoingID(); id != "" { // belt and braces: the id we send as is us
		pp[id] = person{name: pp[id].name, me: true, number: pp[id].number}
	}
	return pp
}

const youLabel = "You"

// nameForNumber finds who is behind a phone number (used by "is typing" events, which carry only the number).
func (pp people) nameForNumber(num string) string {
	if num == "" {
		return ""
	}
	for _, p := range pp {
		if p.number == num && !p.me {
			return p.name
		}
	}
	return ""
}

func (pp people) label(id string) (name string, me bool) {
	p, ok := pp[id]
	switch {
	case ok && p.me:
		return youLabel, true
	case ok && p.name != "":
		return p.name, false
	}
	return "Someone", false
}

func reactionsFromMessage(m *gmproto.Message, pp people) []reactionView {
	var out []reactionView
	idx := map[string]int{}
	for _, e := range m.GetReactions() {
		emoji := e.GetData().GetUnicode()
		if emoji == "" {
			emoji = emojiByType[e.GetData().GetType()]
		}
		if emoji == "" {
			emoji = "◻" // custom/unknown reaction we can't draw
		}
		n, mine := len(e.GetParticipantIDs()), false
		var by []string
		for _, p := range e.GetParticipantIDs() {
			name, me := pp.label(p)
			mine = mine || me
			by = append(by, name)
		}
		if n == 0 {
			n = 1
		}
		if i, ok := idx[emoji]; ok {
			out[i].Count += n
			out[i].Mine = out[i].Mine || mine
			out[i].By = append(out[i].By, by...)
			continue
		}
		idx[emoji] = len(out)
		out = append(out, reactionView{Emoji: emoji, Count: n, Mine: mine, By: by})
	}
	return out
}

// ---- SMS-style text reactions ---------------------------------------------------------------------------------

type tapback struct {
	Emoji  string
	Remove bool
	Target string // quoted text, possibly truncated with an ellipsis
	// Media is set for a reaction to an attachment ("❤️ to a photo", "Reacted 😂 to an image"): "image", "video",
	// "audio" or "any". There is no quoted text, so the target is the nearest earlier message with such an attachment.
	Media string
}

const mediaWord = `(photo|image|picture|gif|sticker|video|movie|audio|voice message|file|attachment)`

var (
	tapMediaRe       = regexp.MustCompile(`^(\S{1,16}) to an? ` + mediaWord + `$`)
	tapMediaReactRe  = regexp.MustCompile(`^Reacted (?:with )?(\S{1,16}) to an? ` + mediaWord + `$`)
	tapMediaRemoveRe = regexp.MustCompile(`^Removed (?:a |an )?(\S{1,16}) from an? ` + mediaWord + `$`)
	// iOS' text forms for an attachment: "Loved a movie", "Laughed at an image"
	tapVerbMediaRe = regexp.MustCompile(`^(Loved|Liked|Disliked|Laughed at|Emphasized|Questioned) an? ` + mediaWord + `$`)
	// iPhones send a reply as "Replied to a message:" plus the reply's own text on the next line
	replyHeaderRe = regexp.MustCompile(`^Replied to a message:?\s*`)
)

// stripReplyHeader removes the "Replied to a message:" wrapper and says whether there was one.
func stripReplyHeader(text string) (string, bool) {
	t := cleanTap(text)
	if loc := replyHeaderRe.FindStringIndex(t); loc != nil {
		return strings.TrimSpace(t[loc[1]:]), true
	}
	return t, false
}

func mediaKindOfWord(w string) string {
	switch w {
	case "photo", "image", "picture", "gif", "sticker":
		return "image"
	case "video", "movie":
		return "video"
	case "audio", "voice message":
		return "audio"
	}
	return "any"
}

// cleanTap drops the invisible spacing characters Google Messages wraps around its reaction texts.
func cleanTap(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		switch r {
		case '\u200a', '\u200b', '\u200c', '\u200d', '\u200e', '\u200f', '\u2009', '\u202f', '\ufeff':
			return -1
		}
		return r
	}, s))
}

func (tb tapback) matches(m msgView, loose bool) bool {
	if tb.Media == "" {
		return targetMatches(m.Text, tb.Target, loose)
	}
	for _, md := range m.Media {
		if tb.Media == "any" || md.Kind == tb.Media {
			return true
		}
	}
	return false
}

const quoted = `[“"‘'](.+?)[”"’']?`

var (
	tapAddRe   = regexp.MustCompile(`^(Loved|Liked|Disliked|Laughed at|Emphasized|Questioned) ` + quoted + `$`)
	tapEmojiRe = regexp.MustCompile(`^Reacted (?:with )?(\S{1,16}) to ` + quoted + `$`)
	// Google Messages' own form: `😂 to “text”` (invisible spacing around it is removed by cleanTap)
	tapGoogleRe = regexp.MustCompile(`^(\S{1,16}) to ` + quoted + `$`)
	tapRemoveRe = regexp.MustCompile(`^Removed (?:a |an )?(heart|like|dislike|laugh|exclamation mark|question mark|\S{1,16}) from ` + quoted + `$`)
)

var tapEmoji = map[string]string{
	"Loved": "❤️", "Liked": "👍", "Disliked": "👎", "Laughed at": "😂", "Emphasized": "‼️", "Questioned": "❓",
	"heart": "❤️", "like": "👍", "dislike": "👎", "laugh": "😂", "exclamation mark": "‼️", "question mark": "❓",
}

// hasLetter reports whether s contains an ASCII letter: `Reacted lol to “x”` must not count as an emoji reaction.
func hasLetter(s string) bool {
	for _, r := range s {
		if r < utf8.RuneSelf && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return true
		}
	}
	return false
}

func parseTapback(text string) (tapback, bool) {
	t, _ := stripReplyHeader(text)
	for _, re := range []*regexp.Regexp{tapMediaRe, tapMediaReactRe, tapMediaRemoveRe} {
		if m := re.FindStringSubmatch(t); m != nil {
			emoji := m[1]
			if hasLetter(emoji) && re == tapMediaRemoveRe { // "Removed a heart from a movie"
				emoji = tapEmoji[emoji]
			}
			if hasLetter(emoji) {
				continue // a word, not an emoji
			}
			if emoji != "" {
				return tapback{Emoji: emoji, Remove: re == tapMediaRemoveRe, Media: mediaKindOfWord(m[2])}, true
			}
		}
	}
	if m := tapVerbMediaRe.FindStringSubmatch(t); m != nil {
		return tapback{Emoji: tapEmoji[m[1]], Media: mediaKindOfWord(m[2])}, true
	}
	if m := tapAddRe.FindStringSubmatch(t); m != nil {
		return tapback{Emoji: tapEmoji[m[1]], Target: m[2]}, true
	}
	if m := tapEmojiRe.FindStringSubmatch(t); m != nil && !hasLetter(m[1]) {
		return tapback{Emoji: m[1], Target: m[2]}, true
	}
	if m := tapGoogleRe.FindStringSubmatch(t); m != nil && !hasLetter(m[1]) {
		return tapback{Emoji: m[1], Target: m[2]}, true
	}
	if m := tapRemoveRe.FindStringSubmatch(t); m != nil {
		emoji := tapEmoji[m[1]]
		if emoji == "" && !hasLetter(m[1]) {
			emoji = m[1]
		}
		if emoji != "" {
			return tapback{Emoji: emoji, Remove: true, Target: m[2]}, true
		}
	}
	return tapback{}, false
}

// targetMatches: the quoted text equals the message text exactly or, when loose, is a truncated prefix of it. iOS cuts a
// long quote and ends it with an ellipsis ("…" or "..."); only such a quote counts as truncated (a plain trailing full stop
// does not), and it must be long enough to mean something (8+ characters) so "o…" cannot grab the newest message that
// starts with an o.
func targetMatches(msgText, target string, loose bool) bool {
	msgText, target = strings.TrimSpace(msgText), strings.TrimSpace(target)
	if msgText == "" || target == "" {
		return false
	}
	if msgText == target {
		return true
	}
	if !loose {
		return false
	}
	cut := ""
	switch {
	case strings.HasSuffix(target, "…"):
		cut = strings.TrimSuffix(target, "…")
	case strings.HasSuffix(target, "..."):
		cut = strings.TrimSuffix(target, "...")
	default:
		return false
	}
	cut = strings.TrimSpace(cut)
	return utf8.RuneCountInString(cut) >= 8 && strings.HasPrefix(msgText, cut)
}

// foldScanLimit bounds how far back a reaction looks for its message (and so the cost of folding a hostile thread).
const foldScanLimit = 300

// stripVS drops the emoji variation selector so "❤" and "❤️" count as the same reaction.
func stripVS(s string) string { return strings.ReplaceAll(s, "\ufe0f", "") }

// foldTapbacks takes messages sorted oldest first and returns them with text reactions attached to their targets. Each
// message is parsed once; a reaction looks back at most foldScanLimit messages.
func foldTapbacks(ms []msgView) []msgView {
	tbs := make([]tapback, len(ms))
	isTap := make([]bool, len(ms))
	for i, m := range ms {
		tbs[i], isTap[i] = parseTapback(m.Text)
	}
	reactors := map[int][]reactorEmoji{} // target index -> reactions in the order they happened
	hidden := map[int]bool{}
	for i, m := range ms {
		if !isTap[i] {
			continue
		}
		tb := tbs[i]
		find := func(loose bool) int {
			for j := i - 1; j >= 0 && i-j <= foldScanLimit; j-- {
				if hidden[j] || isTap[j] {
					continue
				}
				if tb.matches(ms[j], loose) {
					return j
				}
			}
			return -1
		}
		target := find(false)
		if target < 0 && tb.Media == "" {
			target = find(true) // a truncated quote
		}
		if target < 0 {
			continue // no target in this window: leave the message as ordinary text
		}
		key, name, mine := "id:"+m.SenderID, m.Sender, m.Dir == "out"
		if m.SenderID == "" {
			key = "name:" + name // never equal to the "me" key, whatever a stranger calls themselves
		}
		if mine {
			key, name = "me", ""
		}
		cur := reactors[target]
		kept := cur[:0:0]
		for _, r := range cur {
			if r.key == key && (!tb.Remove || stripVS(r.emoji) == stripVS(tb.Emoji)) {
				continue // removal, or a new reaction replacing this person's old one
			}
			kept = append(kept, r)
		}
		if !tb.Remove {
			kept = append(kept, reactorEmoji{key, name, tb.Emoji, mine})
		}
		reactors[target] = kept
		hidden[i] = true
	}
	out := make([]msgView, 0, len(ms))
	for i, m := range ms {
		if hidden[i] {
			continue
		}
		if rs := reactors[i]; len(rs) > 0 {
			m.Reactions = mergeReactors(m.Reactions, rs)
		}
		out = append(out, m)
	}
	return out
}

type reactorEmoji struct {
	key, name, emoji string
	mine             bool
}

func mergeReactors(existing []reactionView, rs []reactorEmoji) []reactionView {
	out := append([]reactionView(nil), existing...)
	idx := map[string]int{}
	for i, r := range out {
		idx[stripVS(r.Emoji)] = i
	}
	for _, r := range rs {
		i, ok := idx[stripVS(r.emoji)]
		if !ok {
			idx[stripVS(r.emoji)] = len(out)
			out = append(out, reactionView{Emoji: r.emoji, Text: true})
			i = len(out) - 1
		}
		out[i].Count++
		if r.mine {
			out[i].Mine = true
			out[i].By = append(out[i].By, youLabel)
		} else if r.name != "" {
			out[i].By = append(out[i].By, r.name)
		} else {
			out[i].By = append(out[i].By, "Someone")
		}
	}
	return out
}
