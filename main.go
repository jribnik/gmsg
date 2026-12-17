// gmsg: a tiny Google Messages (SMS/MMS/RCS) CLI built on mautrix-gmessages' libgm.
// No Matrix server. Session credentials live in ~/.config/gmsg/session.json (0600).
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"go.mau.fi/util/exhttp"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

func sessionPath() string {
	if p := os.Getenv("GMSG_SESSION"); p != "" {
		return p
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = filepath.Join(os.Getenv("HOME"), ".config")
	}
	return filepath.Join(dir, "gmsg", "session.json")
}

// loadSessionNoCookies reads session.json only (used by `gmsg login`, whose job is to replace the cookies).
func loadSessionNoCookies() (*libgm.AuthData, error) {
	data, err := os.ReadFile(sessionPath())
	if err != nil {
		return nil, err
	}
	var ad libgm.AuthData
	if err := json.Unmarshal(data, &ad); err != nil {
		return nil, err
	}
	return &ad, nil
}

func loadSession() (*libgm.AuthData, error) {
	data, err := os.ReadFile(sessionPath())
	if err != nil {
		return nil, err
	}
	var ad libgm.AuthData
	if err := json.Unmarshal(data, &ad); err != nil {
		return nil, err
	}
	// A Google-account session keeps its login cookies in the Keychain, not in session.json.
	if ad.DestRegID != uuid.Nil {
		c, gen, err := loadCookiesGen()
		switch {
		case errors.Is(err, errNoCookies):
			return nil, errors.New("the session has no Google cookies in the Keychain: this looks like an old QR session. Run `gmsg unpair`, then `gmsg pair`")
		case err != nil:
			return nil, errors.New("the stored Google cookies could not be read (" + err.Error() + "). Run `gmsg login` to sign in again; the phone pairing is kept")
		}
		ad.SetCookies(c)
		cookieGens.Store(&ad, gen)
	}
	return &ad, nil
}

// writeFileAtomic writes data to path through a fresh 0600 temp file in the same directory, then renames it over the target,
// so a reader never sees a partial file and two writers never share a temp name.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	_, statErr := os.Stat(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if statErr != nil { // only a directory gmsg just created is tightened; an existing one (say $HOME) is left alone
		_ = os.Chmod(dir, 0o700)
	}
	f, err := os.CreateTemp(dir, ".session-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	return nil
}

// sessionJSON is the session as stored on disk: for a Google-account session the cookies are left out (they live in the Keychain).
func sessionJSON(ad *libgm.AuthData) ([]byte, error) {
	data, err := json.Marshal(ad)
	if err != nil {
		return nil, err
	}
	if ad.DestRegID != uuid.Nil {
		var generic map[string]json.RawMessage
		if err := json.Unmarshal(data, &generic); err != nil {
			return nil, err
		}
		delete(generic, "cookies")
		return json.Marshal(generic)
	}
	return data, nil
}

// saveSession updates session.json with refreshed tokens. It never touches the cookies (only the keepalive, `pair` and
// `login` write those) and it never creates the file: a process that outlives `gmsg unpair` must not bring the session back.
func saveSession(ad *libgm.AuthData) error {
	if _, err := os.Stat(sessionPath()); err != nil {
		return nil
	}
	data, err := sessionJSON(ad)
	if err != nil {
		return err
	}
	return writeFileAtomic(sessionPath(), data)
}

// createSession writes a new session (pair) or replaces the cookies of one (login): session.json plus, for a
// Google-account session, a new generation of the cookies in the Keychain, all under the rotation lock.
func createSession(ctx context.Context, ad *libgm.AuthData) error {
	unlock, err := lockRotation(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if ad.DestRegID != uuid.Nil {
		ad.CookiesLock.RLock()
		cookies := maps.Clone(ad.Cookies)
		ad.CookiesLock.RUnlock()
		if len(cookies) > 0 {
			gen, err := saveCookiesGen(cookies)
			if err != nil {
				return err
			}
			cookieGens.Store(ad, gen)
		}
	}
	data, err := sessionJSON(ad)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(sessionPath(), data); err != nil {
		return err
	}
	clearRevoked()
	markRotation() // fresh cookies: no rotation is due for a while
	return nil
}

type app struct {
	cli    *libgm.Client
	auth   *libgm.AuthData
	ready  chan struct{}
	once   sync.Once
	paired chan struct{}
	fatal  chan error
	msgs   chan *libgm.WrappedMessage // incoming message events, consumed by `listen`
	typing chan *gmproto.TypingData   // "is typing" events, consumed by `web`
}

func newApp(ad *libgm.AuthData, verbose bool) *app {
	level := zerolog.WarnLevel
	if verbose {
		level = zerolog.DebugLevel
	}
	log := zerolog.New(zerolog.ConsoleWriter{Out: os.Stderr, TimeFormat: time.Stamp}).Level(level).With().Timestamp().Logger()
	a := &app{auth: ad, ready: make(chan struct{}), paired: make(chan struct{}, 1), fatal: make(chan error, 1), msgs: make(chan *libgm.WrappedMessage, 1024), typing: make(chan *gmproto.TypingData, 64)}
	a.cli = libgm.NewClient(ad, nil, log, exhttp.SensibleClientSettings)
	a.cli.SetEventHandler(a.onEvent)
	return a
}

func (a *app) onEvent(raw any) {
	switch evt := raw.(type) {
	case *events.ClientReady:
		a.once.Do(func() { close(a.ready) })
	case *events.PairSuccessful:
		_ = saveSession(a.auth)
		select {
		case a.paired <- struct{}{}:
		default:
		}
	case *events.GaiaLoggedOut:
		a.sendFatal(errors.New("session was logged out; run `gmsg pair` again"))
	case *events.ListenFatalError:
		err := fmt.Errorf("fatal listen error: %v", evt.Error)
		if isCookie401(evt.Error) && a.auth != nil && a.auth.DestRegID != uuid.Nil {
			err = fmt.Errorf("%w\nthe Google login cookies have expired: run `gmsg login` (signs in again; the phone pairing is kept)", err)
		}
		a.sendFatal(err)
	case *events.AuthTokenRefreshed:
		_ = saveSession(a.auth) // keep a long-running listener's refreshed tokens on disk
	case *events.PhoneNotResponding:
		fmt.Fprintln(os.Stderr, "warning: phone is not responding (offline?)")
	case *events.PhoneRespondingAgain:
		fmt.Fprintln(os.Stderr, "phone is responding again")
	case *gmproto.TypingData:
		select {
		case a.typing <- evt:
		default: // nobody is reading (not `web`) or a burst: typing is ephemeral, drop it
		}
	case *libgm.WrappedMessage:
		select {
		case a.msgs <- evt:
		default:
			fmt.Fprintln(os.Stderr, "warning: message queue full, dropping a message event")
		}
	}
}

func (a *app) sendFatal(err error) {
	select {
	case a.fatal <- err:
	default:
	}
}

func (a *app) connect(ctx context.Context) error {
	if err := a.cli.Connect(ctx); err != nil {
		return err
	}
	// libgm (v0.2611.x) defines events.ClientReady but never emits it: its own bridge treats Connect as done once
	// long polling has started, and the post-connect step (acks, set-active-session) takes about 3 s. So wait a
	// short settle time instead, returning early on ClientReady (should a future libgm emit it) or a fatal error.
	select {
	case <-a.ready:
		return nil
	case err := <-a.fatal:
		return err
	case <-time.After(connectSettle):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// connectSettle is how long connect waits for libgm's post-connect step before using the client.
const connectSettle = 7 * time.Second

func (a *app) close() {
	a.cli.Disconnect()
	_ = saveSession(a.auth) // persist refreshed tokens
}

func ts(micro int64) string {
	if micro == 0 {
		return "-"
	}
	return time.UnixMicro(micro).Local().Format("2006-01-02 15:04")
}

func cmdList(ctx context.Context, n int, verbose bool) error {
	ad, err := loadSession()
	if err != nil {
		return fmt.Errorf("no session (%v); run `gmsg pair` first", err)
	}
	startKeepAlive(ctx, ad) // renew the Google cookies before connecting (and every ten minutes while running)
	a, err := connectApp(ctx, ad, verbose)
	if err != nil {
		return err
	}
	defer a.close()
	resp, err := a.cli.ListConversations(ctx, &gmproto.ListConversationsRequest{
		Count:  int64(n),
		Folder: gmproto.ListConversationsRequest_INBOX,
	})
	if err != nil {
		return err
	}
	for _, c := range resp.GetConversations() {
		kind := strings.TrimPrefix(c.GetType().String(), "")
		preview := strings.ReplaceAll(c.GetLatestMessage().GetDisplayContent(), "\n", " ")
		if len(preview) > 60 {
			preview = preview[:60] + "..."
		}
		unread := " "
		if c.GetUnread() {
			unread = "*"
		}
		fmt.Printf("%s %s  %-5s %-24.24s  %s\n", unread, ts(c.GetLastMessageTimestamp()), kind, c.GetName(), preview)
		fmt.Printf("    id=%s\n", c.GetConversationID())
	}
	return nil
}

func randomID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func cmdSend(ctx context.Context, number, text string, verbose bool) error {
	ad, err := loadSession()
	if err != nil {
		return fmt.Errorf("no session (%v); run `gmsg pair` first", err)
	}
	// Confirmation is interactive on purpose: there is no --yes flag.
	fmt.Printf("About to send via Google Messages:\n  To:   %s\n  Text: %q\nType 'yes' to send: ", number, text)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	if strings.TrimSpace(line) != "yes" {
		return errors.New("cancelled, nothing sent")
	}
	startKeepAlive(ctx, ad) // renew the Google cookies before connecting (and every ten minutes while running)
	a, err := connectApp(ctx, ad, verbose)
	if err != nil {
		return err
	}
	defer a.close()
	conv, err := a.cli.GetOrCreateConversation(ctx, &gmproto.GetOrCreateConversationRequest{
		Numbers: []*gmproto.ContactNumber{{MysteriousInt: 2, Number: number, Number2: number}},
	})
	if err != nil {
		return err
	}
	c := conv.GetConversation()
	if c.GetConversationID() == "" {
		return fmt.Errorf("no conversation returned (status %s)", conv.GetStatus())
	}
	req := buildSendRequest(c, text, randomID())
	resp, err := a.cli.SendMessage(ctx, req)
	if err != nil {
		return err
	}
	fmt.Printf("Send status: %s (conversation type %s)\n", resp.GetStatus(), c.GetType())
	if resp.GetStatus() != gmproto.SendMessageResponse_SUCCESS {
		return fmt.Errorf("send not successful: %s", resp.GetStatus())
	}
	time.Sleep(2 * time.Second)
	return nil
}

// cmdListen prints one JSON line per incoming message to stdout (diagnostics go to stderr) and,
// with --webhook, also POSTs the same JSON. It never sends anything to the phone or any contact.
func cmdListen(ctx context.Context, args []string, verbose bool) error {
	fs := flag.NewFlagSet("listen", flag.ContinueOnError)
	webhook := fs.String("webhook", "", "also POST each message's JSON to this URL (e.g. http://127.0.0.1:8787/sms)")
	includeOld := fs.Bool("include-old", false, "also emit messages libgm flags as old (replayed history after a reconnect)")
	outgoing := fs.Bool("outgoing", false, "also emit messages sent from the phone (direction \"out\")")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *webhook != "" && !strings.HasPrefix(*webhook, "http://") && !strings.HasPrefix(*webhook, "https://") {
		return errors.New("--webhook must be an http:// or https:// URL")
	}
	ad, err := loadSession()
	if err != nil {
		return fmt.Errorf("no session (%v); run `gmsg pair` first", err)
	}
	startKeepAlive(ctx, ad) // renew the Google cookies before connecting (and every ten minutes while running)
	a, err := connectApp(ctx, ad, verbose)
	if err != nil {
		return err
	}
	defer a.close()
	fmt.Fprintln(os.Stderr, "listening for incoming messages (Ctrl-C to stop)...")

	lookup := func(c context.Context, id string) (*gmproto.Conversation, error) {
		return a.cli.GetConversation(c, id)
	}
	seen := newSeenSet(2048)
	httpClient := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse // a 307/308 would re-POST the message to wherever the webhook points; take the answer as is
	}}
	out := json.NewEncoder(os.Stdout)
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-a.fatal:
			return err
		case evt := <-a.msgs:
			if evt.IsOld && !*includeOld {
				continue
			}
			rec, ok := buildRecord(ctx, evt.Message, evt.IsOld, *outgoing, lookup)
			if !ok || !seen.add(rec.ID) {
				continue
			}
			if err := out.Encode(rec); err != nil { // Encode appends the newline
				return err
			}
			if *webhook != "" {
				body, _ := json.Marshal(rec)
				if err := postWebhook(ctx, httpClient, *webhook, body, time.Second); err != nil {
					fmt.Fprintf(os.Stderr, "webhook failed for message %s: %s\n", rec.ID, errReason(err)) // never the raw error: its URL may carry a token
				}
			}
		}
	}
}

func cmdUnpair(ctx context.Context, verbose bool) error {
	if ad, err := loadSession(); err != nil {
		fmt.Fprintln(os.Stderr, "could not load the session, removing it locally only:", err)
	} else if err := newApp(ad, verbose).cli.Unpair(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "remote unpair failed (remove the device in the phone app if needed):", err)
	}
	// Under the rotation lock, so a running keepalive cannot write cookies back while they are being removed; once the
	// session file is gone those processes stop (keepAlive and saveSession both check for it).
	lctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	unlock, err := lockRotation(lctx)
	if err != nil {
		return fmt.Errorf("could not take the rotation lock (another gmsg is renewing the cookies; try again): %w", err)
	}
	defer unlock()
	err = os.Remove(sessionPath())
	if err != nil && os.IsNotExist(err) {
		err = nil
	}
	_ = deleteCookies() // a Google-account session's cookies live in the Keychain
	clearRevoked()
	fmt.Fprintln(os.Stderr, "Note: this removes the pairing and the stored cookies from this Mac. It does not sign the Google session out; do that at myaccount.google.com if the cookies may have leaked.")
	return err
}

// debugCmds holds developer-only commands; empty in a normal build.
var debugCmds = map[string]func(context.Context, []string) error{}

func main() {
	args := os.Args[1:]
	verbose := false
	if len(args) > 0 && args[len(args)-1] == "-v" {
		verbose, args = true, args[:len(args)-1]
	}
	usage := func() {
		fmt.Fprintln(os.Stderr, "usage: gmsg pair | login | keepalive | set-giphy-key | list [count] | send <+number> <text> | listen [--webhook URL] [--include-old] [--outgoing] | web [--addr 127.0.0.1:8765] | unpair   [-v last, for debug logs]")
		os.Exit(2)
	}
	if len(args) == 0 {
		usage()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	var err error
	switch args[0] {
	case "set-giphy-key":
		err = cmdSetGiphyKey()
	case "keepalive":
		err = cmdKeepalive(ctx)
	case "login":
		err = cmdLogin(ctx, verbose)
	case "pair", "pair-google":
		err = cmdPairGoogle(ctx, verbose)
	case "list":
		n := 15
		if len(args) > 1 {
			fmt.Sscan(args[1], &n)
		}
		err = cmdList(ctx, n, verbose)
	case "send":
		if len(args) < 3 {
			usage()
		}
		err = cmdSend(ctx, args[1], strings.Join(args[2:], " "), verbose)
	case "listen":
		err = cmdListen(ctx, args[1:], verbose)
	case "web":
		err = cmdWeb(ctx, args[1:], verbose)
	case "unpair":
		err = cmdUnpair(ctx, verbose)
	default:
		if f, ok := debugCmds[args[0]]; ok { // only filled in by a build with -tags debug (debugmsg.go)
			err = f(ctx, args[1:])
		} else {
			usage()
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// connectApp connects, and if Google answers 401 because the cookies in memory are stale, retries once with whatever the
// Keychain holds now (the keepalive job may have stored newer, valid ones).
func connectApp(ctx context.Context, ad *libgm.AuthData, verbose bool) (*app, error) {
	for attempt := 0; ; attempt++ {
		a := newApp(ad, verbose)
		err := a.connect(ctx)
		if err == nil {
			return a, nil
		}
		a.cli.Disconnect()
		if attempt >= 1 || !isCookie401(err) || ad.DestRegID == uuid.Nil {
			return nil, err
		}
		stored, sgen, lerr := loadCookiesGen()
		ad.CookiesLock.RLock()
		cur := make(map[string]string, len(ad.Cookies))
		for k, v := range ad.Cookies {
			cur[k] = v
		}
		ad.CookiesLock.RUnlock()
		if lerr != nil || sameCookies(stored, cur) {
			return nil, err
		}
		fmt.Fprintln(os.Stderr, "the cookies in memory were stale; retrying with the ones in the Keychain")
		ad.SetCookies(stored)
		cookieGens.Store(ad, sgen)
		time.Sleep(time.Second)
	}
}
