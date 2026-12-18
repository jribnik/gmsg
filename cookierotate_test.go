package main

import (
	"context"
	"errors"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func rotateServer(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(h)
	old := rotateURL
	rotateURL = srv.URL
	t.Cleanup(func() { rotateURL = old; srv.Close() })
}

func TestRotateCookiesMergesRenewedValues(t *testing.T) {
	var gotCookie, gotCT, gotOrigin, gotBody, gotMethod string
	rotateServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotCookie, gotCT, gotOrigin = r.Method, r.Header.Get("Cookie"), r.Header.Get("Content-Type"), r.Header.Get("Origin")
		b := make([]byte, 100)
		n, _ := r.Body.Read(b)
		gotBody = string(b[:n])
		http.SetCookie(w, &http.Cookie{Name: "__Secure-1PSIDTS", Value: "newts", Path: "/", MaxAge: 600})
		http.SetCookie(w, &http.Cookie{Name: "__Secure-3PSIDTS", Value: "newts3", Path: "/"})
		http.SetCookie(w, &http.Cookie{Name: "GONE", Value: "x", Path: "/", MaxAge: -1}) // an expiry is not a renewal
		w.Write([]byte(`)]}'  [["identity.hfcr",600]]`))
	})
	in := map[string]string{"SID": "sid", "__Secure-1PSIDTS": "oldts", "GONE": "keep"}
	out, changed, err := rotateCookies(context.Background(), in)
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if out["__Secure-1PSIDTS"] != "newts" || out["__Secure-3PSIDTS"] != "newts3" || out["SID"] != "sid" || out["GONE"] != "keep" {
		t.Fatalf("bad merge: %v", out)
	}
	if in["__Secure-1PSIDTS"] != "oldts" {
		t.Fatal("input map was modified")
	}
	if gotMethod != "POST" || gotCT != "application/json" || gotOrigin != "https://accounts.google.com" || gotBody != `[000,"-0000000000000000000"]` {
		t.Fatalf("unexpected request: %s %s %s %s", gotMethod, gotCT, gotOrigin, gotBody)
	}
	if !strings.Contains(gotCookie, "SID=sid") || !strings.Contains(gotCookie, "__Secure-1PSIDTS=oldts") {
		t.Fatalf("cookies not sent: %q", gotCookie)
	}
}

func TestRotateCookiesNoChange(t *testing.T) {
	rotateServer(t, func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	_, changed, err := rotateCookies(context.Background(), map[string]string{"SID": "a"})
	if err != nil || changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
}

func TestRotateCookiesStatusHandling(t *testing.T) {
	for _, c := range []struct {
		code int
		want error
	}{{401, errCookiesRevoked}, {403, errCookiesRevoked}, {429, errRotateLimited}} {
		rotateServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(c.code) })
		if _, _, err := rotateCookies(context.Background(), map[string]string{"SID": "a"}); err != c.want {
			t.Errorf("HTTP %d: want %v, got %v", c.code, c.want, err)
		}
	}
	rotateServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) })
	if _, _, err := rotateCookies(context.Background(), map[string]string{"SID": "a"}); err == nil || strings.Contains(err.Error(), "SID") {
		t.Errorf("500 should be a plain error without cookie data, got %v", err)
	}
}

func TestRotateDoesNotFollowRedirects(t *testing.T) {
	hits := 0
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer target.Close()
	rotateServer(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, http.StatusFound) })
	if _, _, err := rotateCookies(context.Background(), map[string]string{"SID": "secret"}); err == nil {
		t.Fatal("a redirect must be an error, not followed")
	}
	if hits != 0 {
		t.Fatal("redirect was followed (the cookies would have gone to another host)")
	}
}

func keepAliveEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GMSG_KEYCHAIN_SERVICE", "gmsg-test-"+strings.ReplaceAll(t.Name(), "/", "_"))
	dir := t.TempDir()
	t.Setenv("GMSG_SESSION", dir+"/session.json") // keepAlive only works while a session exists
	t.Setenv("GMSG_STATE_DIR", dir+"/state")
	if err := os.WriteFile(dir+"/session.json", []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { deleteCookies() })
}

func TestKeepAliveAdoptsCookiesAnotherProcessRenewed(t *testing.T) {
	keepAliveEnv(t)
	hits := 0
	rotateServer(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.SetCookie(w, &http.Cookie{Name: "__Secure-1PSIDTS", Value: "fromgoogle", Path: "/"})
	})
	older := map[string]string{"SID": "s", "__Secure-1PSIDTS": "old"}
	newer := map[string]string{"SID": "s", "__Secure-1PSIDTS": "renewed-by-launchd"}
	if err := saveCookies(newer); err != nil {
		t.Skipf("keychain unavailable here: %v", err)
	}
	markRotation() // the other process rotated just now
	ad := libgm.NewAuthData()
	ad.SetCookies(older)
	changed, err := keepAlive(context.Background(), ad)
	if err != nil || !changed || hits != 0 {
		t.Fatalf("changed=%v err=%v hits=%d (should adopt without contacting Google)", changed, err, hits)
	}
	if ad.Cookies["__Secure-1PSIDTS"] != "renewed-by-launchd" {
		t.Fatalf("did not adopt the stored cookies: %v", ad.Cookies)
	}
	// still within the gap: nothing more is sent
	if changed, err = keepAlive(context.Background(), ad); err != nil || changed || hits != 0 {
		t.Fatalf("second call: changed=%v err=%v hits=%d", changed, err, hits)
	}
}

func TestKeepAliveRotatesWhenDueAndStoresTheResult(t *testing.T) {
	keepAliveEnv(t)
	hits := 0
	rotateServer(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.SetCookie(w, &http.Cookie{Name: "__Secure-1PSIDTS", Value: "fromgoogle", Path: "/"})
	})
	cur := map[string]string{"SID": "s", "__Secure-1PSIDTS": "old"}
	if err := saveCookies(cur); err != nil {
		t.Skipf("keychain unavailable here: %v", err)
	}
	os.MkdirAll(rotationStateDir(), 0o700)
	os.WriteFile(stateFile("rotated"), []byte(strconv.FormatInt(time.Now().Add(-time.Hour).Unix(), 10)), 0o600)
	ad := libgm.NewAuthData()
	ad.SetCookies(cur)
	changed, err := keepAlive(context.Background(), ad)
	if err != nil || !changed || hits != 1 {
		t.Fatalf("changed=%v err=%v hits=%d", changed, err, hits)
	}
	if got, _ := loadCookies(); got["__Secure-1PSIDTS"] != "fromgoogle" {
		t.Fatalf("rotation not stored: %v", got)
	}
	if time.Since(lastRotation()) > time.Minute {
		t.Fatal("rotation time not recorded")
	}
}

func TestConcurrentKeepAlivesRotateOnlyOnce(t *testing.T) {
	keepAliveEnv(t)
	var mu sync.Mutex
	hits := 0
	rotateServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		time.Sleep(150 * time.Millisecond) // a slow answer, so the others really do queue behind the lock
		http.SetCookie(w, &http.Cookie{Name: "__Secure-1PSIDTS", Value: "fromgoogle", Path: "/"})
	})
	cur := map[string]string{"SID": "s", "__Secure-1PSIDTS": "old"}
	if err := saveCookies(cur); err != nil {
		t.Skipf("keychain unavailable here: %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ad := libgm.NewAuthData()
			ad.SetCookies(cur)
			if _, err := keepAlive(context.Background(), ad); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if hits != 1 {
		t.Fatalf("Google was asked %d times; the lock and the gap should allow exactly 1", hits)
	}
}

func TestIsCookie401(t *testing.T) {
	if !isCookie401(errors.New("fatal listen error: http 401 while polling")) || isCookie401(errors.New("http 500")) || isCookie401(nil) {
		t.Fatal("isCookie401 wrong")
	}
}

// A rotation by another process (the launchd job) must be adopted within seconds, not at the next ten-minute tick: Google
// stops accepting the old cookies at once, so waiting means minutes of 401 pings and a dead long poll.
func TestRunningProcessAdoptsAnotherProcessesRotationPromptly(t *testing.T) {
	keepAliveEnv(t)
	rotateServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "__Secure-1PSIDTS", Value: "fromgoogle", Path: "/"})
	})
	old := rotateWatchEvery
	rotateWatchEvery = 20 * time.Millisecond
	t.Cleanup(func() { rotateWatchEvery = old })
	if err := saveCookies(map[string]string{"SID": "s", "__Secure-1PSIDTS": "v1"}); err != nil {
		t.Skipf("keychain unavailable here: %v", err)
	}
	ad := libgm.NewAuthData()
	ad.DestRegID = uuid.New()
	ad.SetCookies(map[string]string{"SID": "s", "__Secure-1PSIDTS": "v1"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startKeepAlive(ctx, ad) // its first rotation hits the fake Google and stores "fromgoogle"
	time.Sleep(100 * time.Millisecond)
	// another process rotates: stores its cookies, then moves the marker (as keepAlive does)
	if _, err := saveCookiesGen(map[string]string{"SID": "s", "__Secure-1PSIDTS": "from-launchd"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond) // the marker has one-second resolution
	markRotation()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ad.CookiesLock.RLock()
		v := ad.Cookies["__Secure-1PSIDTS"]
		ad.CookiesLock.RUnlock()
		if v == "from-launchd" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the other process's cookies were not adopted before the next ten-minute tick")
}
