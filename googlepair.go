package main

// `gmsg pair-google`: pair with the Google account instead of the QR code. Google's own web client does this, and the
// phone then treats the session as an account session (which is what hands out attachment download ids).
//
// A real Chrome window is opened on a throw-away profile; you sign in to Google there. gmsg then reads the Google
// cookies the page holds, runs Google's BotGuard script in that page to get the attestation token the server requires,
// and starts the pairing: an emoji is shown here, and you tap the same emoji on the phone. The cookies go to the
// Keychain (see cookiestore.go), never into session.json, and the temporary Chrome profile is deleted afterwards.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
	"github.com/rs/zerolog"
	"go.mau.fi/util/exhttp"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
)

const (
	googleLoginURL  = "https://accounts.google.com/AccountChooser?continue=https://messages.google.com/web/config"
	googleConfigURL = "https://messages.google.com/web/config"
)

// the cookies libgm's account login cannot work without
var googleCookieRequired = []string{"SID", "HSID", "SSID", "APISID", "SAPISID", "OSID"}

func chromePath() (string, error) {
	if p := os.Getenv("GMSG_CHROME"); p != "" {
		return p, nil
	}
	for _, p := range []string{
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
	} {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	if p, err := exec.LookPath("google-chrome"); err == nil {
		return p, nil
	}
	return "", errors.New("Chrome not found; install it or set GMSG_CHROME to its executable")
}

// pickGoogleCookies keeps the Google login cookies. Besides the ones libgm needs, the renewal request needs the rest of
// the session family (__Secure-1PSID, __Secure-3PSIDTS, ...), so every google.com cookie is kept. OSID is scoped to
// messages.google.com, the rest to .google.com; for a name seen on several hosts the intended host wins.
func pickGoogleCookies(all []*network.Cookie) (map[string]string, error) {
	out := map[string]string{}
	preferred := map[string]bool{}
	for _, c := range all {
		d := strings.TrimPrefix(c.Domain, ".")
		if d != "google.com" && !strings.HasSuffix(d, ".google.com") {
			continue
		}
		want := "google.com"
		if c.Name == "OSID" || c.Name == "__Secure-OSID" {
			want = "messages.google.com"
		}
		if _, seen := out[c.Name]; seen && (preferred[c.Name] || d != want) {
			continue
		}
		out[c.Name] = c.Value
		preferred[c.Name] = d == want
	}
	var missing []string
	for _, r := range googleCookieRequired {
		if out[r] == "" {
			missing = append(missing, r)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("the browser session lacks cookies %v (not signed in?)", missing)
	}
	return out, nil
}

// chromeCommonArgs are the launch flags shared by both phases (nothing that marks the browser as automated).
func chromeCommonArgs(profile string) []string {
	return []string{"--user-data-dir=" + profile, "--no-first-run", "--no-default-browser-check", "--disable-sync", "--disable-extensions"}
}

// chromeDebugArgs adds a local debugging port. The port must be an explicit number: --remote-debugging-port=0 makes Chrome
// report navigator.webdriver = true (verified), and Google then refuses the sign-in ("Couldn't sign you in") and BotGuard sees
// an automated browser. TestDebugPortDoesNotMarkTheBrowserAsAutomated pins this.
func chromeDebugArgs(profile string, port int, url string) []string {
	return append(chromeCommonArgs(profile), fmt.Sprintf("--remote-debugging-port=%d", port), "--remote-debugging-address=127.0.0.1", url)
}

func browserSignIn(ctx context.Context, wantToken bool) (map[string]string, *libgm.BotGuardToken, error) {
	chrome, err := chromePath()
	if err != nil {
		return nil, nil, err
	}
	profile, err := os.MkdirTemp("", "gmsg-chrome-")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(profile)

	// Google refuses sign-in in a browser that looks automated ("This browser or app may not be secure", "Couldn't sign you
	// in" right after the email). Two phases keep every automation signal away from the sign-in itself:
	//  1. Chrome starts exactly as a person would start it (only a throw-away profile), with NO debugging port. You sign in.
	//  2. Chrome is closed cleanly, which writes the signed-in session to the profile, and is started again on the SAME
	//     profile with a local debugging port. That second window opens the already-signed-in messages page, and only then
	//     do we attach, read the cookies and get the attestation token.
	// The port is an explicit one (see chromeDebugArgs: port 0 would mark the browser as automated) and it is checked that the
	// Chrome we started is the process listening on it, so a process that grabbed the port first is noticed. (While that second window is up the port is reachable by local processes; Chrome's CDP
	// has no authentication.)
	proc1 := exec.CommandContext(ctx, chrome, append(chromeCommonArgs(profile), googleLoginURL)...)
	if err := proc1.Start(); err != nil {
		return nil, nil, fmt.Errorf("could not start Chrome: %w", err)
	}
	exited1 := make(chan struct{})
	go func() { _ = proc1.Wait(); close(exited1) }()
	defer func() { _ = proc1.Process.Kill() }()
	fmt.Println("A Chrome window is opening. Sign in to the Google account that your phone's Messages uses.")
	fmt.Println("When you see a page of plain text starting with  [[  (or the sign-in has finished), come back here and press Enter.")
	lineCh := make(chan error, 1)
	go func() { _, err := bufio.NewReader(os.Stdin).ReadString('\n'); lineCh <- err }()
	select {
	case err := <-lineCh:
		if err != nil { // closed or non-interactive stdin would otherwise end phase 1 before anyone signed in
			return nil, nil, errors.New("gmsg login/pair needs an interactive terminal (could not read Enter)")
		}
	case <-exited1: // the window was closed: the session is already on disk
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case <-time.After(15 * time.Minute):
		return nil, nil, errors.New("timed out waiting for the Google sign-in")
	}
	_ = proc1.Process.Signal(syscall.SIGTERM) // a clean exit flushes the cookies to the profile
	select {
	case <-exited1:
	case <-time.After(15 * time.Second):
		_ = proc1.Process.Kill()
		<-exited1
	}
	_ = os.Remove(filepath.Join(profile, "DevToolsActivePort"))
	fmt.Println("Signed in. Opening the messages page to read the session (this window closes by itself)...")
	want, err := freePort()
	if err != nil {
		return nil, nil, err
	}
	proc := exec.CommandContext(ctx, chrome, chromeDebugArgs(profile, want, googleConfigURL)...)
	if err := proc.Start(); err != nil {
		return nil, nil, fmt.Errorf("could not start Chrome: %w", err)
	}
	defer func() { _ = proc.Process.Kill(); _, _ = proc.Process.Wait() }()
	port := want
	if err := waitDebugPort(ctx, port, proc.Process.Pid, 30*time.Second); err != nil {
		return nil, nil, err
	}
	var targetID string
	deadline := time.Now().Add(90 * time.Second)
	for targetID == "" {
		if time.Now().After(deadline) {
			return nil, nil, errors.New("the messages page did not open (was the sign-in completed?)")
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(time.Second):
		}
		targetID = findTab(port, googleConfigURL)
	}
	alloc, cancelAlloc := remote.NewAllocator(ctx, fmt.Sprintf("http://127.0.0.1:%d/", port))
	defer cancelAlloc()
	bctx, cancelBrowser := chromedp.NewContext(alloc, chromedp.WithTargetID(target.ID(targetID)))
	defer cancelBrowser()
	// the tab list can show a navigation that has not committed yet: wait until the page really is the config page
	for i := 0; ; i++ {
		href, err := chromedp.Run(bctx, chromedp.Evaluate[string](`location.href`))
		if err == nil && strings.HasPrefix(href, googleConfigURL) {
			break
		}
		if i >= 80 {
			return nil, nil, errors.New("the sign-in page did not finish loading")
		}
		time.Sleep(250 * time.Millisecond)
	}
	all, err := chromedp.Call(bctx, network.GetCookies, network.GetCookiesParams{URLs: []string{"https://messages.google.com/", "https://accounts.google.com/", "https://www.google.com/"}})
	if err != nil {
		return nil, nil, err
	}
	cookies, err := pickGoogleCookies(all.Cookies)
	if err != nil {
		return nil, nil, err
	}
	var token *libgm.BotGuardToken
	if wantToken {
		bgResult, err := chromedp.Run(bctx, chromedp.Evaluate[map[string]string](libgm.BotGuardExtractJS, chromedp.EvalAwaitPromise))
		if err != nil {
			return nil, nil, fmt.Errorf("BotGuard script failed: %w", err)
		}
		if token, err = libgm.ParseBotGuardToken(bgResult["botguard_token"]); err != nil {
			return nil, nil, err
		}
	}
	cancelBrowser() // everything needed from the browser is in hand
	_ = proc.Process.Kill()
	return cookies, token, nil
}

func newQuietClient(ad *libgm.AuthData, verbose bool) *libgm.Client {
	level := zerolog.WarnLevel
	if verbose {
		level = zerolog.DebugLevel
	}
	log := zerolog.New(zerolog.ConsoleWriter{Out: os.Stderr, TimeFormat: time.Stamp}).Level(level).With().Timestamp().Logger()
	cli := libgm.NewClient(ad, nil, log, exhttp.SensibleClientSettings)
	cli.SetEventHandler(func(any) {})
	return cli
}

func cmdPairGoogle(ctx context.Context, verbose bool) error {
	if _, err := os.Stat(sessionPath()); err == nil {
		return fmt.Errorf("a session already exists at %s; run `gmsg unpair` first (or delete it)", sessionPath())
	}
	cookies, token, err := browserSignIn(ctx, true)
	if err != nil {
		return err
	}
	fmt.Println("Signed in. Starting the pairing with your phone (keep the phone unlocked and Messages open)...")
	ad := libgm.NewAuthData()
	ad.SetCookies(cookies)
	cli := newQuietClient(ad, verbose)
	if err := cli.FetchConfig(ctx); err != nil {
		return fmt.Errorf("could not load the web client config with those cookies: %w", err)
	}
	bgCtx, bgCancel := context.WithCancel(ctx)
	defer bgCancel()
	emoji, sess, err := cli.StartGaiaPairing(ctx, bgCtx, token)
	if err != nil {
		cli.Disconnect()
		if errors.Is(err, events.ErrAttestationRequired) {
			return errors.New("Google rejected the BotGuard attestation; try again")
		}
		return fmt.Errorf("could not start pairing: %w", err)
	}
	fmt.Printf("\nOn your phone, tap this emoji:   %s\n\nWaiting for you to confirm on the phone...\n", emoji)
	if _, err := cli.FinishGaiaPairing(ctx, sess); err != nil {
		cli.Disconnect()
		return fmt.Errorf("pairing did not finish: %w", err)
	}
	cli.Disconnect()
	if err := createSession(ctx, ad); err != nil { // cookies go to the Keychain, the rest to session.json
		return err
	}
	fmt.Println("Paired with your Google account. Session saved to", sessionPath(), "(cookies are in the macOS Keychain).")
	fmt.Println("You can close the Chrome profile; nothing of it was kept.")
	return nil
}

// waitDebugPort waits until the Chrome process we started (pid) is the one listening on the debugging port we gave it. A
// process that grabbed the port first would be listening instead, and we refuse to talk to it.
func waitDebugPort(ctx context.Context, port, pid int, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		out, _ := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-a", fmt.Sprintf("-iTCP:%d", port), "-sTCP:LISTEN", "-Fp").Output()
		listeners := map[int]bool{}
		for _, line := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(line, "p") {
				if n, err := strconv.Atoi(line[1:]); err == nil {
					listeners[n] = true
				}
			}
		}
		switch {
		case listeners[pid]:
			return nil
		case len(listeners) > 0:
			return errors.New("another process is listening on Chrome's debugging port; refusing to continue")
		}
		if time.Now().After(deadline) {
			return errors.New("Chrome did not open its debugging port")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// findTab returns the id of the first page tab whose URL starts with prefix, or "".
func findTab(port int, prefix string) string {
	c := &http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/json/list", port))
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var tabs []struct {
		ID   string `json:"id"`
		Type string `json:"type"`
		URL  string `json:"url"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tabs) != nil {
		return ""
	}
	for _, t := range tabs {
		if t.Type == "page" && strings.HasPrefix(t.URL, prefix) {
			return t.ID
		}
	}
	return ""
}

// cmdLogin renews the Google cookies of an existing pairing (they lapse after a while without use) by signing in again
// in Chrome. The phone pairing itself is untouched: only the Keychain item changes.
func cmdLogin(ctx context.Context, verbose bool) error {
	ad, err := loadSessionNoCookies()
	if err != nil {
		return fmt.Errorf("no session to renew (%v); run `gmsg pair`", err)
	}
	cookies, _, err := browserSignIn(ctx, false)
	if err != nil {
		return err
	}
	ad.SetCookies(cookies)
	cli := newQuietClient(ad, verbose)
	if err := cli.FetchConfig(ctx); err != nil {
		return fmt.Errorf("could not load the web client config with those cookies: %w", err)
	}
	if want, got := ad.Mobile.GetSourceID(), cli.Config.GetDeviceInfo().GetEmail(); want != "" && !strings.EqualFold(want, got) {
		return fmt.Errorf("signed in as a different account than the pairing (%s vs %s)", got, want)
	}
	if err := createSession(ctx, ad); err != nil {
		return err
	}
	fmt.Println("Signed in again; the cookies in the Keychain are renewed. Your pairing is unchanged.")
	return nil
}
