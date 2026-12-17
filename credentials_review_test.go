package main

// Regression tests for the credential/session findings of the adversarial review. They use a throw-away Keychain service
// name per test and skip (rather than fail) where the Keychain is not reachable.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/google/uuid"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
)

func encodeForTest(raw []byte) string { return base64.StdEncoding.EncodeToString(raw) }

func bigCookies(tag string) map[string]string {
	return map[string]string{"SID": tag + strings.Repeat("s", 3000), "SAPISID": tag + strings.Repeat("p", 3000), "HSID": tag}
}

func credEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GMSG_KEYCHAIN_SERVICE", "gmsg-test-"+strings.ReplaceAll(t.Name(), "/", "_"))
	dir := t.TempDir()
	t.Setenv("GMSG_SESSION", dir+"/session.json")
	t.Setenv("GMSG_STATE_DIR", dir+"/state")
	t.Cleanup(func() { deleteCookies() })
	if err := saveCookies(map[string]string{"probe": "1"}); err != nil {
		t.Skipf("keychain unavailable here: %v", err)
	}
	deleteCookies()
}

func TestTornCookieWriteIsDetectedNeverReturnedAsAMix(t *testing.T) {
	credEnv(t)
	gen, err := saveCookiesGen(bigCookies("A"))
	if err != nil {
		t.Fatal(err)
	}
	if err := kcWrite(pieceAccount(gen, 0), strings.Repeat("Z", 1500)); err != nil { // a crash / concurrent writer replaced one piece
		t.Fatal(err)
	}
	if m, _, err := loadCookiesGen(); err == nil {
		t.Fatalf("a set with a replaced piece was accepted: %d cookies", len(m))
	}
	if err := saveCookies(bigCookies("B")); err != nil { // the next write repairs it
		t.Fatal(err)
	}
	if m, _, err := loadCookiesGen(); err != nil || !strings.HasPrefix(m["SID"], "B") {
		t.Fatalf("not repaired: %v %v", err, len(m))
	}
}

func TestLegacyCookieFormatStillLoadsAndIsConvertedOnWrite(t *testing.T) {
	credEnv(t)
	raw, _ := json.Marshal(map[string]string{"SID": "legacy-sid"})
	// the pre-review layout: pointer = piece count, pieces "google-cookies.<i>"
	enc := encodeForTest(raw)
	if err := kcWrite(legacyAccount(0), enc); err != nil {
		t.Fatal(err)
	}
	if err := kcWrite(keychainAccount, "1"); err != nil {
		t.Fatal(err)
	}
	m, gen, err := loadCookiesGen()
	if err != nil || gen != 0 || m["SID"] != "legacy-sid" {
		t.Fatalf("legacy read: %v gen=%d %v", err, gen, m)
	}
	if _, err := saveCookiesGen(map[string]string{"SID": "new"}); err != nil {
		t.Fatal(err)
	}
	if _, err := kcRead(legacyAccount(0)); err == nil {
		t.Fatal("the legacy piece was left behind")
	}
	if m, gen, err := loadCookiesGen(); err != nil || gen == 0 || m["SID"] != "new" {
		t.Fatalf("after conversion: %v gen=%d %v", err, gen, m)
	}
}

func TestConcurrentCookieReadersNeverSeeAMixedSet(t *testing.T) {
	credEnv(t)
	if err := saveCookies(bigCookies("A")); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var bad, ok atomic.Int64
	for r := 0; r < 3; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				m, _, err := loadCookiesGen()
				if err != nil {
					continue // detected and refused is acceptable
				}
				tag := m["SID"][:1]
				if m["SAPISID"][:1] != tag || m["HSID"] != tag {
					bad.Add(1)
				} else {
					ok.Add(1)
				}
			}
		}()
	}
	for i := 0; i < 12; i++ {
		tag := "AB"[i%2 : i%2+1]
		if err := saveCookies(bigCookies(tag)); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
	if bad.Load() != 0 {
		t.Fatalf("%d reads returned a mix of two generations (%d good reads)", bad.Load(), ok.Load())
	}
}

func TestDeleteCookiesRemovesInterruptedWritesAndLegacyOrphans(t *testing.T) {
	credEnv(t)
	// orphans: legacy pieces whose count item is gone, and v2 pieces of a write that never committed
	kcWrite(legacyAccount(0), "orphan0")
	kcWrite(legacyAccount(1), "orphan1")
	kcWrite(keychainAccount+".next", "777")
	kcWrite(pieceAccount(777, 0), "orphanv2")
	kcWrite(pieceAccount(777, 1), "orphanv2b")
	if err := deleteCookies(); err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{legacyAccount(0), legacyAccount(1), keychainAccount + ".next", pieceAccount(777, 0), pieceAccount(777, 1), keychainAccount} {
		if _, err := kcRead(a); err == nil {
			t.Errorf("item %q survived deleteCookies", a)
		}
	}
}

func TestGenerationsOnlyMoveForward(t *testing.T) {
	credEnv(t)
	g1, _ := saveCookiesGen(map[string]string{"a": "1"})
	g2, _ := saveCookiesGen(map[string]string{"a": "2"})
	if g2 <= g1 {
		t.Fatalf("generation went %d -> %d", g1, g2)
	}
}

func keepEnv(t *testing.T) *libgm.AuthData {
	credEnv(t)
	os.MkdirAll(rotationStateDir(), 0o700)
	if err := os.WriteFile(sessionPath(), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	return libgm.NewAuthData()
}

func TestKeepAliveDoesNotAdoptAnOlderStoredSet(t *testing.T) {
	ad := keepEnv(t)
	var sent string
	rotateServer(t, func(w http.ResponseWriter, r *http.Request) { sent = r.Header.Get("Cookie") })
	saveCookies(map[string]string{"SID": "stored-older", "__Secure-1PSIDTS": "old"})
	ad.SetCookies(map[string]string{"SID": "ours-newer", "__Secure-1PSIDTS": "new"})
	cookieGens.Store(ad, time.Now().Add(time.Hour).UnixNano()) // we hold a newer generation than the stored one
	os.WriteFile(stateFile("rotated"), []byte(strconv.FormatInt(time.Now().Add(-time.Hour).Unix(), 10)), 0o600)
	if _, err := keepAlive(context.Background(), ad); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent, "ours-newer") || strings.Contains(sent, "stored-older") {
		t.Fatalf("rotated from the wrong set: %q", sent)
	}
}

func TestKeepAliveDoesNothingAfterUnpair(t *testing.T) {
	ad := keepEnv(t)
	hits := 0
	rotateServer(t, func(w http.ResponseWriter, r *http.Request) { hits++ })
	ad.SetCookies(map[string]string{"SID": "s"})
	os.Remove(sessionPath())
	if _, err := keepAlive(context.Background(), ad); err == nil || hits != 0 {
		t.Fatalf("keepAlive ran with no session: err=%v hits=%d", err, hits)
	}
	if _, err := loadCookies(); err == nil {
		t.Fatal("cookies were written back after unpair")
	}
}

func TestRevokedLoginIsRememberedAndNotRetried(t *testing.T) {
	ad := keepEnv(t)
	hits := 0
	rotateServer(t, func(w http.ResponseWriter, r *http.Request) { hits++; w.WriteHeader(401) })
	ad.SetCookies(map[string]string{"SID": "s"})
	if _, err := keepAlive(context.Background(), ad); err != errCookiesRevoked || hits != 1 {
		t.Fatalf("err=%v hits=%d", err, hits)
	}
	for i := 0; i < 3; i++ {
		if _, err := keepAlive(context.Background(), ad); err != errCookiesRevoked {
			t.Fatalf("err=%v", err)
		}
	}
	if hits != 1 {
		t.Fatalf("Google was contacted %d times with dead cookies", hits)
	}
	clearRevoked()
	if isRevoked() {
		t.Fatal("clearRevoked did not clear")
	}
}

func TestRotationTimestampInTheFutureDoesNotStopRotation(t *testing.T) {
	ad := keepEnv(t)
	hits := 0
	rotateServer(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.SetCookie(w, &http.Cookie{Name: "__Secure-1PSIDTS", Value: "fresh", Path: "/"})
	})
	ad.SetCookies(map[string]string{"SID": "s", "__Secure-1PSIDTS": "old"})
	os.MkdirAll(rotationStateDir(), 0o700)
	os.WriteFile(stateFile("rotated"), []byte(strconv.FormatInt(time.Now().Add(72*time.Hour).Unix(), 10)), 0o600)
	if _, err := keepAlive(context.Background(), ad); err != nil || hits != 1 {
		t.Fatalf("err=%v hits=%d (a future timestamp must count as stale)", err, hits)
	}
}

func TestSetCookieExpiriesAndForeignDomainsAreNotStored(t *testing.T) {
	rotateServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "SID", Value: "EXPIRED", Path: "/", Expires: time.Now().Add(-time.Hour)})
		http.SetCookie(w, &http.Cookie{Name: "TRACK", Value: "x", Path: "/", Domain: "tracker.example"})
		http.SetCookie(w, &http.Cookie{Name: "__Secure-1PSIDTS", Value: "ok", Path: "/", Domain: ".google.com"})
	})
	out, changed, err := rotateCookies(context.Background(), map[string]string{"SID": "keep"})
	if err != nil || !changed || out["SID"] != "keep" || out["__Secure-1PSIDTS"] != "ok" {
		t.Fatalf("%v %v %v", err, changed, out)
	}
	if _, bad := out["TRACK"]; bad {
		t.Fatal("a cookie for a foreign domain was stored")
	}
}

func TestSaveSessionNeverCreatesTheFileNorTouchesCookies(t *testing.T) {
	credEnv(t)
	ad := libgm.NewAuthData()
	ad.DestRegID = uuid.New()
	ad.SetCookies(map[string]string{"SID": "memory-only"})
	if err := saveSession(ad); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sessionPath()); err == nil {
		t.Fatal("saveSession resurrected a removed session")
	}
	if _, err := loadCookies(); err == nil {
		t.Fatal("saveSession wrote cookies")
	}
	// once a session exists it is updated in place, still without cookies
	if err := createSession(context.Background(), ad); err != nil {
		t.Fatal(err)
	}
	stored, _ := loadCookies()
	ad.SetCookies(map[string]string{"SID": "stale-writer"})
	if err := saveSession(ad); err != nil {
		t.Fatal(err)
	}
	if again, _ := loadCookies(); again["SID"] != stored["SID"] {
		t.Fatal("a refresh-time saveSession overwrote the cookies with a stale copy")
	}
}

func TestConcurrentSaveSessionNeverCorruptsTheFileAndKeepsItPrivate(t *testing.T) {
	credEnv(t)
	t.Setenv("GMSG_SESSION", t.TempDir()+"/newdir/session.json") // gmsg creates (and tightens) its own directory; an existing one is left alone
	ad := libgm.NewAuthData()
	if err := createSession(context.Background(), ad); err != nil {
		t.Fatal(err)
	}
	// a loose leftover temp file from an older build must not loosen the real file's mode
	os.WriteFile(sessionPath()+".tmp", []byte("x"), 0o644)
	var wg sync.WaitGroup
	var failures atomic.Int64
	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				if err := saveSession(ad); err != nil {
					failures.Add(1)
				}
				b, err := os.ReadFile(sessionPath())
				var v map[string]any
				if err != nil || json.Unmarshal(b, &v) != nil {
					failures.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if failures.Load() != 0 {
		t.Fatalf("%d failed or unparsable saves/reads under concurrency", failures.Load())
	}
	if fi, _ := os.Stat(sessionPath()); fi.Mode().Perm() != 0o600 {
		t.Fatalf("session.json mode %v", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(filepath.Dir(sessionPath())); fi.Mode().Perm() != 0o700 {
		t.Fatalf("session dir mode %v", fi.Mode().Perm())
	}
}

func TestIsCookie401IsNotASubstringMatch(t *testing.T) {
	for msg, want := range map[string]bool{
		"fatal listen error: http 401 while polling": true, "status_code=401": true, "dial tcp 10.0.0.1:4010: refused": false,
		"id 14012 not found": false, "http 500": false,
	} {
		if isCookie401(errString(msg)) != want {
			t.Errorf("%q: want %v", msg, want)
		}
	}
}

type errString string

func (e errString) Error() string { return string(e) }

var _ = network.Cookie{}
