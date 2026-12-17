package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
	"github.com/google/uuid"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
)

func TestPickGoogleCookies(t *testing.T) {
	mk := func(name, domain, val string) *network.Cookie {
		return &network.Cookie{Name: name, Domain: domain, Value: val}
	}
	all := []*network.Cookie{
		mk("SID", ".google.com", "sid"), mk("HSID", ".google.com", "hsid"), mk("SSID", ".google.com", "ssid"),
		mk("APISID", ".google.com", "apisid"), mk("SAPISID", ".google.com", "sapisid"),
		mk("OSID", ".google.com", "wrong"), mk("OSID", "messages.google.com", "osid"),
		mk("__Secure-1PSIDTS", ".google.com", "ts"), mk("__Secure-1PSID", ".google.com", "psid"), mk("NID", ".google.com", "nid"),
		mk("tracker", ".example.com", "nope"), mk("lookalike", "evilgoogle.com", "nope"),
	}
	got, err := pickGoogleCookies(all)
	if err != nil {
		t.Fatal(err)
	}
	if got["OSID"] != "osid" || got["SID"] != "sid" || got["__Secure-1PSIDTS"] != "ts" || got["__Secure-1PSID"] != "psid" || got["NID"] != "nid" {
		t.Fatalf("unexpected pick: %v", got)
	}
	if _, bad := got["tracker"]; bad {
		t.Fatal("non-google cookie kept")
	}
	if _, bad := got["lookalike"]; bad {
		t.Fatal("lookalike domain kept")
	}
	if _, err := pickGoogleCookies(all[:3]); err == nil || !strings.Contains(err.Error(), "SAPISID") {
		t.Fatalf("missing cookies must be reported, got %v", err)
	}
}

// A Google-account session must keep its cookies out of session.json and bring them back from the keychain.
func TestSessionCookiesGoToKeychain(t *testing.T) {
	t.Setenv("GMSG_KEYCHAIN_SERVICE", "gmsg-test-"+strings.ReplaceAll(t.Name(), "/", "_"))
	t.Setenv("GMSG_SESSION", t.TempDir()+"/session.json")
	t.Setenv("GMSG_STATE_DIR", t.TempDir())
	defer deleteCookies()
	ad := libgm.NewAuthData()
	ad.DestRegID = uuid.New()
	ad.SetCookies(map[string]string{"SID": "secret-sid-value", "SAPISID": "secret-sapisid-value"})
	if err := createSession(context.Background(), ad); err != nil {
		t.Skipf("keychain unavailable here: %v", err)
	}
	raw, err := os.ReadFile(sessionPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret-") || strings.Contains(string(raw), "cookies") {
		t.Fatalf("cookies leaked into session.json: %s", raw)
	}
	back, err := loadSession()
	if err != nil {
		t.Fatal(err)
	}
	if back.Cookies["SID"] != "secret-sid-value" || back.Cookies["SAPISID"] != "secret-sapisid-value" {
		t.Fatalf("cookies not restored: %v", back.Cookies)
	}
}

// A QR session (no DestRegID) is untouched by all this.
func TestQRSessionNeverTouchesKeychain(t *testing.T) {
	t.Setenv("GMSG_KEYCHAIN_SERVICE", "gmsg-test-"+strings.ReplaceAll(t.Name(), "/", "_"))
	t.Setenv("GMSG_SESSION", t.TempDir()+"/session.json")
	t.Setenv("GMSG_STATE_DIR", t.TempDir())
	if err := createSession(context.Background(), libgm.NewAuthData()); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSession(); err != nil {
		t.Fatal(err)
	}
	if _, err := loadCookies(); err != errNoCookies {
		t.Fatalf("keychain must stay empty, got %v", err)
	}
}

// Drives a real (headless) Chrome against a local page: the same chromedp calls cmdPairGoogle uses for the cookies and
// the awaited-promise script. Off by default; run with GMSG_CHROME_TEST=1.
func TestChromeCookiesAndPromise(t *testing.T) {
	if os.Getenv("GMSG_CHROME_TEST") == "" {
		t.Skip("set GMSG_CHROME_TEST=1 to run")
	}
	chrome, err := chromePath()
	if err != nil {
		t.Skip(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "SID", Value: "abc", Path: "/"})
		w.Write([]byte("<html><body>hi</body></html>"))
	}))
	defer srv.Close()
	dir := t.TempDir()
	alloc, cancelA := chromedp.NewExecAllocator(context.Background(), chromedp.ExecPath(chrome), chromedp.UserDataDir(dir),
		chromedp.Flag("headless", true), chromedp.Flag("no-first-run", true))
	defer cancelA()
	ctx, cancel := chromedp.NewContext(alloc)
	defer cancel()
	ctx, cancelT := context.WithTimeout(ctx, 60*time.Second)
	defer cancelT()
	if _, err := chromedp.Run(ctx, chromedp.Navigate(srv.URL)); err != nil {
		t.Fatal(err)
	}
	loc, err := chromedp.Run(ctx, chromedp.Location())
	if err != nil || !strings.HasPrefix(loc, srv.URL) {
		t.Fatalf("location %q err %v", loc, err)
	}
	res, err := chromedp.Call(ctx, network.GetCookies, network.GetCookiesParams{URLs: []string{srv.URL}})
	if err != nil || len(res.Cookies) != 1 || res.Cookies[0].Value != "abc" {
		t.Fatalf("cookies %v err %v", res.Cookies, err)
	}
	out, err := chromedp.Run(ctx, chromedp.Evaluate[map[string]string](`(async () => { await new Promise(r => setTimeout(r, 50)); return {botguard_token: "tok"} })()`, chromedp.EvalAwaitPromise))
	if err != nil || out["botguard_token"] != "tok" {
		t.Fatalf("promise result %v err %v", out, err)
	}
}

// Chrome started the way cmdPairGoogle starts it (plain launch + local debugging port, nothing attached while the user
// signs in) must be findable by tab URL and attachable afterwards, and must not announce itself as automated.
func TestPlainLaunchThenAttach(t *testing.T) {
	if os.Getenv("GMSG_CHROME_TEST") == "" {
		t.Skip("set GMSG_CHROME_TEST=1 to run")
	}
	chrome, err := chromePath()
	if err != nil {
		t.Skip(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("<html><body>ok</body></html>")) }))
	defer srv.Close()
	profile := t.TempDir()
	want, _ := freePort()
	proc := exec.Command(chrome, append([]string{"--headless=new"}, chromeDebugArgs(profile, want, srv.URL+"/web/config")...)...)
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proc.Process.Kill(); _, _ = proc.Process.Wait() }()
	port := want
	if err := waitDebugPort(context.Background(), port, proc.Process.Pid, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	var id string
	for i := 0; i < 60 && id == ""; i++ {
		time.Sleep(500 * time.Millisecond)
		id = findTab(port, srv.URL+"/web/config")
	}
	if id == "" {
		t.Fatal("tab not found")
	}
	alloc, cancelA := remote.NewAllocator(context.Background(), fmt.Sprintf("http://127.0.0.1:%d/", port))
	defer cancelA()
	ctx, cancel := chromedp.NewContext(alloc, chromedp.WithTargetID(target.ID(id)))
	defer cancel()
	ctx, cancelT := context.WithTimeout(ctx, 30*time.Second)
	defer cancelT()
	var loc string
	for i := 0; i < 40; i++ {
		loc, err = chromedp.Run(ctx, chromedp.Evaluate[string](`location.href`))
		if err == nil && strings.HasSuffix(loc, "/web/config") {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if err != nil || !strings.HasSuffix(loc, "/web/config") {
		t.Fatalf("attach failed: %q %v", loc, err)
	}
	wd, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`navigator.webdriver`))
	t.Logf("navigator.webdriver=%v err=%v", wd, err)
}

// The two-phase sign-in depends on a persistent cookie surviving "SIGTERM Chrome, start it again on the same profile".
func TestTwoPhaseProfileKeepsTheSignedInCookie(t *testing.T) {
	if os.Getenv("GMSG_CHROME_TEST") == "" {
		t.Skip("set GMSG_CHROME_TEST=1 to run")
	}
	chrome, err := chromePath()
	if err != nil {
		t.Skip(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "SID", Value: "signed-in-marker", Path: "/", Expires: time.Now().Add(24 * time.Hour)})
		w.Write([]byte("<html><body>hi</body></html>"))
	}))
	defer srv.Close()
	profile := t.TempDir()
	p1 := exec.Command(chrome, append([]string{"--headless=new"}, append(chromeCommonArgs(profile), srv.URL)...)...)
	if err := p1.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second)
	_ = p1.Process.Signal(syscall.SIGTERM)
	done := make(chan struct{})
	go func() { _ = p1.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		_ = p1.Process.Kill()
		t.Fatal("Chrome did not exit on SIGTERM")
	}
	os.Remove(filepath.Join(profile, "DevToolsActivePort"))
	want, _ := freePort()
	p2 := exec.Command(chrome, append([]string{"--headless=new"}, chromeDebugArgs(profile, want, "about:blank")...)...)
	if err := p2.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p2.Process.Kill(); _, _ = p2.Process.Wait() }()
	port := want
	if err := waitDebugPort(context.Background(), port, p2.Process.Pid, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	var id string
	for i := 0; i < 40 && id == ""; i++ {
		time.Sleep(250 * time.Millisecond)
		id = findTab(port, "about:blank")
		if id == "" {
			id = findTab(port, srv.URL)
		}
	}
	if id == "" {
		t.Fatal("no tab")
	}
	alloc, cancelA := remote.NewAllocator(context.Background(), fmt.Sprintf("http://127.0.0.1:%d/", port))
	defer cancelA()
	ctx, cancel := chromedp.NewContext(alloc, chromedp.WithTargetID(target.ID(id)))
	defer cancel()
	ctx, cancelT := context.WithTimeout(ctx, 30*time.Second)
	defer cancelT()
	res, err := chromedp.Call(ctx, network.GetCookies, network.GetCookiesParams{URLs: []string{srv.URL}})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range res.Cookies {
		if c.Name == "SID" && c.Value == "signed-in-marker" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the cookie set before SIGTERM was gone after the restart: %v", res.Cookies)
	}
}

// Regression: --remote-debugging-port=0 sets navigator.webdriver, which made Google answer "Couldn't sign you in".
func TestDebugPortDoesNotMarkTheBrowserAsAutomated(t *testing.T) {
	if os.Getenv("GMSG_CHROME_TEST") == "" {
		t.Skip("set GMSG_CHROME_TEST=1 to run")
	}
	chrome, err := chromePath()
	if err != nil {
		t.Skip(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("<html>x</html>")) }))
	defer srv.Close()
	profile := t.TempDir()
	want, _ := freePort()
	p := exec.Command(chrome, append([]string{"--headless=new"}, chromeDebugArgs(profile, want, srv.URL)...)...)
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Process.Kill(); _, _ = p.Process.Wait() }()
	port := want
	if err := waitDebugPort(context.Background(), port, p.Process.Pid, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	var id string
	for i := 0; i < 40 && id == ""; i++ {
		time.Sleep(250 * time.Millisecond)
		id = findTab(port, srv.URL)
	}
	alloc, cancelA := remote.NewAllocator(context.Background(), fmt.Sprintf("http://127.0.0.1:%d/", port))
	defer cancelA()
	ctx, cancel := chromedp.NewContext(alloc, chromedp.WithTargetID(target.ID(id)))
	defer cancel()
	ctx, cancelT := context.WithTimeout(ctx, 20*time.Second)
	defer cancelT()
	var wd bool
	for i := 0; i < 20; i++ {
		if wd, err = chromedp.Run(ctx, chromedp.Evaluate[bool](`navigator.webdriver`)); err == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err != nil || wd {
		t.Fatalf("navigator.webdriver=%v err=%v: the launch flags mark the browser as automated", wd, err)
	}
	// and the flag that caused the regression really does set it, so this test would notice
	for _, a := range chromeDebugArgs(profile, want, "x") {
		if strings.Contains(a, "remote-debugging-port=0") {
			t.Fatal("port 0 is back in the launch arguments")
		}
	}
}

// waitDebugPort must refuse a port that some other process is listening on.
func TestWaitDebugPortRefusesAnImpostor(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port
	if err := waitDebugPort(context.Background(), port, os.Getpid()+100000, 3*time.Second); err == nil || !strings.Contains(err.Error(), "another process") {
		t.Fatalf("an unrelated listener was accepted: %v", err)
	}
	if err := waitDebugPort(context.Background(), port, os.Getpid(), 3*time.Second); err != nil {
		t.Fatalf("the real owner (this test process) was refused: %v", err)
	}
}
