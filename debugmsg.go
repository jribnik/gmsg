//go:build debug

package main

import (
	"context"
	"fmt"
	"strings"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func dbgWalk(m protoreflect.Message, ind string) {
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsList() && fd.Message() != nil:
			l := v.List()
			for i := 0; i < l.Len(); i++ {
				fmt.Printf("%s%s[%d]:\n", ind, fd.Name(), i)
				dbgWalk(l.Get(i).Message(), ind+"  ")
			}
		case fd.Message() != nil && !fd.IsMap():
			fmt.Printf("%s%s:\n", ind, fd.Name())
			dbgWalk(v.Message(), ind+"  ")
		case fd.Kind() == protoreflect.BytesKind:
			fmt.Printf("%s%s: <%d bytes>\n", ind, fd.Name(), len(v.Bytes()))
		case fd.Kind() == protoreflect.StringKind:
			s := strings.ReplaceAll(v.String(), "\n", "\\n")
			if len(s) > 100 {
				s = s[:100] + "…"
			}
			fmt.Printf("%s%s: %q\n", ind, fd.Name(), s)
		default:
			fmt.Printf("%s%s: %v\n", ind, fd.Name(), v)
		}
		return true
	})
	if u := m.GetUnknown(); len(u) > 0 {
		fmt.Printf("%s(unknown fields: %d bytes)\n", ind, len(u))
	}
}

func cmdDebugMsg(ctx context.Context, conv string, ids []string) error {
	ad, err := loadSession()
	if err != nil {
		return err
	}
	a := newApp(ad, false)
	if err := a.connect(ctx); err != nil {
		return err
	}
	defer a.close()
	resp, err := a.cli.FetchMessages(ctx, conv, 100, nil)
	if err != nil {
		return err
	}
	for _, m := range resp.GetMessages() {
		for _, id := range ids {
			if m.GetMessageID() == id {
				fmt.Println("=== message", id)
				dbgWalk(proto.Message(m).ProtoReflect(), "  ")
			}
		}
	}
	return nil
}

func cmdDebugPage(ctx context.Context, conv string, count int64) error {
	ad, err := loadSession()
	if err != nil {
		return err
	}
	a := newApp(ad, false)
	if err := a.connect(ctx); err != nil {
		return err
	}
	defer a.close()
	var cur *gmproto.Cursor
	total := 0
	for page := 0; page < 12; page++ {
		resp, err := a.cli.FetchMessages(ctx, conv, count, cur)
		if err != nil {
			return err
		}
		n := len(resp.GetMessages())
		total += n
		first, last := "", ""
		if n > 0 {
			first, last = resp.GetMessages()[0].GetMessageID(), resp.GetMessages()[n-1].GetMessageID()
		}
		fmt.Printf("page %d: %d messages (ids %s..%s) total=%d cursorSet=%v totalMessagesField=%d\n", page, n, first, last, total, resp.GetCursor() != nil, resp.GetTotalMessages())
		if n == 0 {
			break
		}
		if resp.GetCursor() != nil {
			cur = resp.GetCursor()
		} else { // the phone sent no cursor: build one from the oldest message we have
			oldest := resp.GetMessages()[n-1]
			cur = &gmproto.Cursor{LastItemID: oldest.GetMessageID(), LastItemTimestamp: oldest.GetTimestamp()}
			fmt.Printf("  (manual cursor from message %s)\n", oldest.GetMessageID())
		}
	}
	return nil
}

func init() {
	debugCmds["debugmsg"] = func(ctx context.Context, a []string) error { return cmdDebugMsg(ctx, a[0], a[1:]) }
	debugCmds["debugpage"] = func(ctx context.Context, a []string) error {
		var c int64
		fmt.Sscan(a[1], &c)
		return cmdDebugPage(ctx, a[0], c)
	}
}

func cmdDebugContacts(ctx context.Context) error {
	ad, err := loadSession()
	if err != nil {
		return err
	}
	a := newApp(ad, false)
	if err := a.connect(ctx); err != nil {
		return err
	}
	defer a.close()
	top, err := a.cli.ListTopContacts(ctx)
	if err != nil {
		return err
	}
	fmt.Println("top contacts:", len(top.GetContacts()))
	for i, c := range top.GetContacts() {
		if i < 2 {
			dbgWalk(c.ProtoReflect(), "  ")
		}
	}
	tok := ""
	total := 0
	for page := 0; page < 30; page++ {
		resp, err := a.cli.ListContacts(ctx, tok)
		if err != nil {
			return err
		}
		total += len(resp.GetContacts())
		if page == 0 {
			for i, c := range resp.GetContacts() {
				if i < 3 {
					fmt.Println("--- contact", i)
					dbgWalk(c.ProtoReflect(), "  ")
				}
			}
		}
		fmt.Printf("page %d: %d contacts, next=%v\n", page, len(resp.GetContacts()), resp.GetNextPageToken() != "")
		if resp.GetNextPageToken() == "" {
			break
		}
		tok = resp.GetNextPageToken()
	}
	fmt.Println("total contacts:", total)
	return nil
}

func init() {
	debugCmds["debugcontacts"] = func(ctx context.Context, a []string) error { return cmdDebugContacts(ctx) }
}
