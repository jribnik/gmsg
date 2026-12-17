package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

// incomingStatusMin is the first MessageStatusType value used for received messages
// (INCOMING_COMPLETE = 100); every outgoing status is below it.
const incomingStatusMin = 100

// Record is the JSON object printed (one per line) and optionally POSTed for each incoming message.
type Record struct {
	ID             string `json:"id"`
	ConversationID string `json:"conversation_id"`
	Sender         string `json:"sender"`      // phone number as Google Messages reports it ("" if unknown)
	SenderName     string `json:"sender_name"` // contact name if known, else ""
	Text           string `json:"text"`
	Timestamp      string `json:"timestamp"` // RFC 3339, UTC
	TimestampMs    int64  `json:"timestamp_ms"`
	Direction      string `json:"direction"` // "in" (or "out" with --outgoing)
	Old            bool   `json:"old,omitempty"`
}

// convLookup fetches a conversation; injected so tests need no phone.
type convLookup func(ctx context.Context, conversationID string) (*gmproto.Conversation, error)

// messageTime converts libgm's timestamp (microseconds in practice) to a time, tolerating ms/s values.
func messageTime(ts int64) time.Time {
	switch {
	case ts > 1e14:
		return time.UnixMicro(ts).UTC()
	case ts > 1e11:
		return time.UnixMilli(ts).UTC()
	case ts > 0:
		return time.Unix(ts, 0).UTC()
	}
	return time.Time{}
}

func messageText(m *gmproto.Message) string {
	var parts []string
	for _, info := range m.GetMessageInfo() {
		if c := info.GetMessageContent().GetContent(); c != "" {
			parts = append(parts, c)
		}
	}
	return strings.Join(parts, "\n")
}

func isIncoming(m *gmproto.Message) bool {
	if m.GetSenderParticipant().GetIsMe() || m.GetParticipantID() == "1" {
		return false
	}
	return m.GetMessageStatus().GetStatus() >= incomingStatusMin
}

// resolveSender returns the sender's number and display name, using the message's own participant
// info first and falling back to the conversation's participant list.
func resolveSender(ctx context.Context, m *gmproto.Message, lookup convLookup) (number, name string) {
	if p := m.GetSenderParticipant(); p != nil {
		number, name = p.GetID().GetNumber(), p.GetFullName()
		if number == "" {
			number = p.GetFormattedNumber()
		}
	}
	if number != "" || lookup == nil || m.GetConversationID() == "" {
		return number, name
	}
	conv, err := lookup(ctx, m.GetConversationID())
	if err != nil || conv == nil {
		return number, name
	}
	for _, p := range conv.GetParticipants() {
		if p.GetIsMe() || p.GetID().GetParticipantID() != m.GetParticipantID() {
			continue
		}
		number = p.GetID().GetNumber()
		if number == "" {
			number = p.GetFormattedNumber()
		}
		if name == "" {
			name = p.GetFullName()
		}
		return number, name
	}
	return number, name
}

// buildRecord turns a message into a Record. ok is false when it should be skipped
// (outgoing without includeOutgoing, or no text yet, e.g. an MMS still downloading).
func buildRecord(ctx context.Context, m *gmproto.Message, old, includeOutgoing bool, lookup convLookup) (rec Record, ok bool) {
	incoming := isIncoming(m)
	if !incoming && !includeOutgoing {
		return rec, false
	}
	text := messageText(m)
	if text == "" || m.GetMessageID() == "" {
		return rec, false
	}
	t := messageTime(m.GetTimestamp())
	if t.IsZero() {
		t = time.Now().UTC() // no usable timestamp on the message: use receive time
	}
	rec = Record{
		ID:             m.GetMessageID(),
		ConversationID: m.GetConversationID(),
		Text:           text,
		Timestamp:      t.Format(time.RFC3339),
		TimestampMs:    t.UnixMilli(),
		Direction:      "in",
		Old:            old,
	}
	if incoming {
		rec.Sender, rec.SenderName = resolveSender(ctx, m, lookup)
	} else {
		rec.Direction = "out"
	}
	return rec, true
}

// seenSet remembers recently emitted message IDs so status updates of the same message are not re-emitted.
type seenSet struct {
	mu    sync.Mutex
	ids   map[string]struct{}
	order []string
	max   int
}

func newSeenSet(max int) *seenSet { return &seenSet{ids: map[string]struct{}{}, max: max} }

// add reports whether id was new.
func (s *seenSet) add(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, dup := s.ids[id]; dup {
		return false
	}
	s.ids[id] = struct{}{}
	s.order = append(s.order, id)
	if len(s.order) > s.max {
		delete(s.ids, s.order[0])
		s.order = s.order[1:]
	}
	return true
}

// postWebhook POSTs the record as JSON, retrying a few times on network errors and 5xx/429.
func postWebhook(ctx context.Context, client *http.Client, url string, body []byte, backoff time.Duration) error {
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(backoff << (attempt - 1)):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "gmsg")
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		switch {
		case resp.StatusCode < 300:
			return nil
		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
			lastErr = fmt.Errorf("webhook returned %s", resp.Status)
		default:
			return fmt.Errorf("webhook returned %s (not retrying)", resp.Status)
		}
	}
	return lastErr
}
