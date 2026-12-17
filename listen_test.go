package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

func textInfo(s string) []*gmproto.MessageInfo {
	return []*gmproto.MessageInfo{{Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: s}}}}
}

func incomingMsg(id, text string) *gmproto.Message {
	return &gmproto.Message{
		MessageID:      id,
		ConversationID: "conv1",
		ParticipantID:  "2",
		Timestamp:      1_765_000_000_123_456, // microseconds
		MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_COMPLETE},
		MessageInfo:    textInfo(text),
		SenderParticipant: &gmproto.Participant{
			ID:       &gmproto.SmallInfo{Number: "+15551230000", ParticipantID: "2"},
			FullName: "Echo",
		},
	}
}

func TestBuildRecordIncoming(t *testing.T) {
	rec, ok := buildRecord(context.Background(), incomingMsg("m1", "pizza drop at 6"), false, false, nil)
	if !ok {
		t.Fatal("incoming message was skipped")
	}
	if rec.Sender != "+15551230000" || rec.SenderName != "Echo" || rec.Text != "pizza drop at 6" ||
		rec.ID != "m1" || rec.ConversationID != "conv1" || rec.Direction != "in" {
		t.Fatalf("unexpected record: %+v", rec)
	}
	if rec.TimestampMs != 1_765_000_000_123 {
		t.Fatalf("timestamp_ms = %d", rec.TimestampMs)
	}
	if _, err := time.Parse(time.RFC3339, rec.Timestamp); err != nil {
		t.Fatalf("timestamp not RFC3339: %v", err)
	}
}

func TestBuildRecordJSONShape(t *testing.T) {
	rec, _ := buildRecord(context.Background(), incomingMsg("m1", "hi"), false, false, nil)
	raw, _ := json.Marshal(rec)
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"id", "conversation_id", "sender", "sender_name", "text", "timestamp", "timestamp_ms", "direction"} {
		if _, ok := m[k]; !ok {
			t.Errorf("missing JSON key %q in %s", k, raw)
		}
	}
	if _, ok := m["old"]; ok {
		t.Errorf("old should be omitted when false: %s", raw)
	}
}

func TestBuildRecordSkips(t *testing.T) {
	ctx := context.Background()
	out := incomingMsg("m2", "sent by me")
	out.MessageStatus.Status = gmproto.MessageStatusType_OUTGOING_COMPLETE
	if _, ok := buildRecord(ctx, out, false, false, nil); ok {
		t.Error("outgoing message emitted without includeOutgoing")
	}
	rec, ok := buildRecord(ctx, out, false, true, nil)
	if !ok || rec.Direction != "out" || rec.Sender != "" {
		t.Errorf("outgoing with includeOutgoing: ok=%v rec=%+v", ok, rec)
	}
	me := incomingMsg("m3", "from my other sim")
	me.SenderParticipant.IsMe = true
	if _, ok := buildRecord(ctx, me, false, false, nil); ok {
		t.Error("message from self emitted as incoming")
	}
	empty := incomingMsg("m4", "")
	if _, ok := buildRecord(ctx, empty, false, false, nil); ok {
		t.Error("empty-text message (MMS still downloading) was emitted")
	}
	noID := incomingMsg("", "x")
	if _, ok := buildRecord(ctx, noID, false, false, nil); ok {
		t.Error("message without ID was emitted")
	}
}

func TestSenderFallsBackToConversation(t *testing.T) {
	m := incomingMsg("m5", "hello")
	m.SenderParticipant = nil
	lookup := func(_ context.Context, id string) (*gmproto.Conversation, error) {
		if id != "conv1" {
			t.Errorf("lookup for %q", id)
		}
		return &gmproto.Conversation{Participants: []*gmproto.Participant{
			{IsMe: true, ID: &gmproto.SmallInfo{Number: "+15559999999", ParticipantID: "1"}},
			{FullName: "Echo", ID: &gmproto.SmallInfo{Number: "+15551230000", ParticipantID: "2"}},
		}}, nil
	}
	rec, ok := buildRecord(context.Background(), m, false, false, lookup)
	if !ok || rec.Sender != "+15551230000" || rec.SenderName != "Echo" {
		t.Fatalf("ok=%v rec=%+v", ok, rec)
	}
	// A failing lookup still emits the message, with an empty sender.
	failing := func(context.Context, string) (*gmproto.Conversation, error) { return nil, errors.New("boom") }
	rec, ok = buildRecord(context.Background(), m, false, false, failing)
	if !ok || rec.Sender != "" {
		t.Fatalf("lookup failure: ok=%v rec=%+v", ok, rec)
	}
}

func TestMessageTimeUnits(t *testing.T) {
	want := time.Unix(1_765_000_000, 0).UTC()
	for name, ts := range map[string]int64{"sec": 1_765_000_000, "ms": 1_765_000_000_000, "us": 1_765_000_000_000_000} {
		if got := messageTime(ts); !got.Equal(want) {
			t.Errorf("%s: got %v want %v", name, got, want)
		}
	}
	if !messageTime(0).IsZero() {
		t.Error("zero timestamp should be the zero time")
	}
}

func TestSeenSet(t *testing.T) {
	s := newSeenSet(2)
	if !s.add("a") || s.add("a") {
		t.Fatal("dedupe failed")
	}
	s.add("b")
	s.add("c") // evicts "a"
	if !s.add("a") {
		t.Fatal("oldest id should have been evicted")
	}
}

func TestPostWebhookDeliversJSON(t *testing.T) {
	var gotBody []byte
	var gotType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotType = r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	rec, _ := buildRecord(context.Background(), incomingMsg("m1", "hi"), false, false, nil)
	body, _ := json.Marshal(rec)
	if err := postWebhook(context.Background(), srv.Client(), srv.URL, body, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	var back Record
	if err := json.Unmarshal(gotBody, &back); err != nil || back != rec || gotType != "application/json" {
		t.Fatalf("body=%s type=%q err=%v", gotBody, gotType, err)
	}
}

func TestPostWebhookRetries(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	if err := postWebhook(context.Background(), srv.Client(), srv.URL, []byte(`{}`), time.Millisecond); err != nil {
		t.Fatalf("expected success after retries: %v", err)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls = %d, want 3", calls.Load())
	}
}

func TestPostWebhookNoRetryOnClientError(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	if err := postWebhook(context.Background(), srv.Client(), srv.URL, []byte(`{}`), time.Millisecond); err == nil {
		t.Fatal("expected an error for 400")
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1 (no retry on 4xx)", calls.Load())
	}
}

func TestPostWebhookGivesUp(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	if err := postWebhook(context.Background(), srv.Client(), srv.URL, []byte(`{}`), time.Millisecond); err == nil {
		t.Fatal("expected an error after exhausting retries")
	}
	if calls.Load() != 4 {
		t.Fatalf("calls = %d, want 4", calls.Load())
	}
}
