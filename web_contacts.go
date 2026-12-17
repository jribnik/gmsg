package main

// The contact list for "Start chat": the phone's top contacts and all contacts, read once and kept for a few minutes.
// A contact with several numbers comes back as one entry per number (same contact id); the page groups them by name.

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

const (
	contactsTTL      = 10 * time.Minute
	contactsMaxPages = 30
)

type contactView struct {
	ID      string `json:"id"`            // the phone's contact id (several numbers share one)
	PID     string `json:"pid,omitempty"` // participant id, for the photo via /api/avatar
	Name    string `json:"name"`
	Number  string `json:"number"`            // E.164 where the phone knows it
	Display string `json:"display,omitempty"` // as the phone formats it
}

type contactsView struct {
	Top []contactView `json:"top"`
	All []contactView `json:"all"`
}

func contactFromProto(c *gmproto.Contact) (contactView, bool) {
	num := c.GetNumber().GetNumber2()
	if num == "" {
		num = c.GetNumber().GetNumber()
	}
	name := strings.TrimSpace(c.GetName())
	if name == "" {
		name = c.GetNameAgain()
	}
	if num == "" || !numberRe.MatchString(strings.TrimSpace(num)) {
		return contactView{}, false
	}
	return contactView{ID: c.GetContactID(), PID: c.GetParticipantID(), Name: name, Number: strings.TrimSpace(num), Display: c.GetNumber().GetFormattedNumber()}, true
}

func (b *gmBackend) Contacts(ctx context.Context) (contactsView, error) {
	b.contactsLoad.Lock() // one load at a time: concurrent callers wait for it and then use its result
	defer b.contactsLoad.Unlock()
	b.mu.Lock()
	if b.contacts != nil && time.Since(b.contactsAt) < contactsTTL {
		c := *b.contacts
		b.mu.Unlock()
		return c, nil
	}
	b.mu.Unlock()
	var out contactsView
	if top, err := b.cli.ListTopContacts(ctx); err == nil {
		for _, c := range top.GetContacts() {
			if v, ok := contactFromProto(c); ok {
				out.Top = append(out.Top, v)
			}
		}
	}
	tok := ""
	for page := 0; page < contactsMaxPages; page++ {
		resp, err := b.cli.ListContacts(ctx, tok)
		if err != nil {
			if page == 0 {
				return contactsView{}, err
			}
			break // keep what we have
		}
		for _, c := range resp.GetContacts() {
			if v, ok := contactFromProto(c); ok {
				out.All = append(out.All, v)
			}
		}
		if resp.GetNextPageToken() == "" {
			break
		}
		tok = resp.GetNextPageToken()
	}
	sort.SliceStable(out.All, func(i, j int) bool {
		return strings.ToLower(out.All[i].Name) < strings.ToLower(out.All[j].Name)
	})
	b.mu.Lock()
	b.contacts, b.contactsAt = &out, time.Now()
	b.mu.Unlock()
	return out, nil
}

func (s *webServer) handleContacts(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	c, err := s.be.Contacts(ctx)
	if err != nil {
		logWebErr("contacts", err)
		writeErr(w, http.StatusBadGateway, "could not load contacts from the phone")
		return
	}
	if c.Top == nil {
		c.Top = []contactView{}
	}
	if c.All == nil {
		c.All = []contactView{}
	}
	writeJSON(w, http.StatusOK, c)
}
