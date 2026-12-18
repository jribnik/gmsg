package main

// Keeping the Google login alive. The account session authenticates with Google cookies, and Google's own pages renew
// the short-lived one (__Secure-1PSIDTS) about every ten minutes by POSTing to accounts.google.com/RotateCookies. A
// client that never does that is logged out after some hours (seen: 401 SESSION_COOKIE_INVALID overnight). So gmsg does
// the same POST: at the start of the long-running commands, every ten minutes while they run, and from `gmsg keepalive`
// (for a scheduled job). The request is unsigned and authenticated by the cookies alone; the response's Set-Cookie
// headers carry the renewed values. Nothing from the cookies is ever printed.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
)

var rotateURL = "https://accounts.google.com/RotateCookies"

const rotateEvery = 10 * time.Minute

// rotateWatchEvery is how often a running process looks at the rotation marker for a rotation done by another process.
var rotateWatchEvery = 3 * time.Second

var (
	errCookiesRevoked = errors.New("Google no longer accepts the login cookies; run `gmsg login`")
	errRotateLimited  = errors.New("Google asked to slow down (429); will retry later")
)

// rotateCookies asks Google for renewed cookies. It returns the merged cookie set and whether any value changed.
func rotateCookies(ctx context.Context, cookies map[string]string) (map[string]string, bool, error) {
	names := make([]string, 0, len(cookies))
	for k := range cookies {
		names = append(names, k)
	}
	sort.Strings(names)
	var hdr strings.Builder
	for i, k := range names {
		if i > 0 {
			hdr.WriteString("; ")
		}
		hdr.WriteString(k + "=" + cookies[k])
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rotateURL, strings.NewReader(`[000,"-0000000000000000000"]`))
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://accounts.google.com")
	req.Header.Set("Cookie", hdr.String())
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36")
	client := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // no URL (it carries nothing secret, but keep messages short)
		}
		return nil, false, fmt.Errorf("rotation request failed: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, false, errCookiesRevoked
	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, false, errRotateLimited
	case resp.StatusCode != http.StatusOK:
		return nil, false, fmt.Errorf("rotation answered HTTP %d", resp.StatusCode)
	}
	out := make(map[string]string, len(cookies))
	for k, v := range cookies {
		out[k] = v
	}
	changed := false
	for _, c := range resp.Cookies() {
		if c.Value == "" || c.MaxAge < 0 || (!c.Expires.IsZero() && c.Expires.Before(time.Now())) { // an expiry, not a renewal
			continue
		}
		if d := strings.TrimPrefix(strings.ToLower(c.Domain), "."); d != "" && d != "google.com" && d != "accounts.google.com" {
			continue // only Google's own login cookies are accepted from this response
		}
		if out[c.Name] != c.Value {
			out[c.Name] = c.Value
			changed = true
		}
	}
	return out, changed, nil
}

// cookieGens remembers which stored generation each in-memory cookie set corresponds to, so a process only adopts a stored
// set that is strictly newer than its own.
var cookieGens sync.Map // *libgm.AuthData -> int64

func gensOf(ad *libgm.AuthData) int64 {
	if v, ok := cookieGens.Load(ad); ok {
		return v.(int64)
	}
	return 0
}

// keepAlive renews ad's cookies in place and stores the result in the Keychain. It reports whether ad's cookies changed.
// It is safe to call from several processes at once (see cookielock.go): under the lock it first adopts whatever newer set
// the Keychain holds, then rotates only if no rotation happened in the last few minutes. It is the only routine writer of
// the cookie items, and it does nothing when the session has been unpaired.
func keepAlive(ctx context.Context, ad *libgm.AuthData) (bool, error) {
	if isRevoked() {
		return false, errCookiesRevoked
	}
	unlock, err := lockRotation(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	if _, err := os.Stat(sessionPath()); err != nil { // unpaired while we were running: do not resurrect the cookies
		return false, errors.New("no session (unpaired?)")
	}
	ad.CookiesLock.RLock()
	cur := make(map[string]string, len(ad.Cookies))
	for k, v := range ad.Cookies {
		cur[k] = v
	}
	ad.CookiesLock.RUnlock()
	adopted := false
	if stored, sgen, err := loadCookiesGen(); err == nil {
		if sgen > gensOf(ad) || (sgen == 0 && gensOf(ad) == 0 && !sameCookies(stored, cur)) {
			ad.SetCookies(copyCookies(stored)) // another process renewed them: build on those (ad gets its own copy: libgm writes to it)
			cookieGens.Store(ad, sgen)
			cur, adopted = stored, true
		}
	}
	if len(cur) == 0 {
		return false, errNoCookies
	}
	if rotatedRecently() {
		return adopted, nil
	}
	next, changed, err := rotateCookies(ctx, cur)
	if errors.Is(err, errCookiesRevoked) {
		// One 401/403 is not proof: a login in another process may have replaced the stored set since we read it.
		if stored, sgen, lerr := loadCookiesGen(); lerr == nil && sgen > gensOf(ad) && !sameCookies(stored, cur) {
			return adopted, errors.New("cookie rotation rejected; newer cookies are stored, will retry")
		}
		markRevoked()
	}
	if err != nil {
		return adopted, err
	}
	if changed {
		// Google has issued new cookies and the old ones may stop working: keep them in memory whatever happens next.
		ad.SetCookies(copyCookies(next))
		gen, err := saveCookiesGen(next)
		if err != nil {
			return true, err // not marked as rotated, so the next tick saves them again
		}
		cookieGens.Store(ad, gen)
	}
	markRotation()
	return changed || adopted, nil
}

func copyCookies(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

var keepAliveOnce sync.Map // ad -> struct{}: one background ticker per session

// startKeepAlive rotates once now and then every ten minutes until ctx ends. Failures are reported on stderr (never the
// cookie values); a revoked login stops the ticker, since only `gmsg login` can fix it.
func startKeepAlive(ctx context.Context, ad *libgm.AuthData) {
	if ad == nil || ad.DestRegID == uuid.Nil {
		return // QR sessions carry no cookies
	}
	if _, loaded := keepAliveOnce.LoadOrStore(ad, struct{}{}); loaded {
		return
	}
	warnedRevoked := false
	run := func() bool {
		cctx, cancel := context.WithTimeout(ctx, 60*time.Second) // lock wait (up to 30 s) plus the request
		defer cancel()
		changed, err := keepAlive(cctx, ad)
		switch {
		case errors.Is(err, errCookiesRevoked):
			if !warnedRevoked {
				warnedRevoked = true
				fmt.Fprintln(os.Stderr, "warning:", err)
			}
			return false
		case err != nil && !errors.Is(err, errRotateLimited):
			fmt.Fprintln(os.Stderr, "warning: cookie keepalive:", err)
		case changed:
			warnedRevoked = false
			fmt.Fprintf(os.Stderr, "%s Google cookies renewed\n", time.Now().Format("15:04:05"))
		}
		return true
	}
	run()
	go func() { // keeps polling after a revoke: `gmsg login` clears the marker and the next tick adopts the fresh cookies
		t := time.NewTicker(rotateEvery)
		defer t.Stop()
		// Another process (the launchd keepalive job) may rotate between our ticks, and Google stops accepting the old
		// cookies at once, so our pings and long poll would answer 401 until the next tick. The rotation marker is
		// written after the new cookies are stored: when it moves, adopt them now.
		w := time.NewTicker(rotateWatchEvery)
		defer w.Stop()
		seen := lastRotation()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				run()
				seen = lastRotation()
			case <-w.C:
				if r := lastRotation(); !r.Equal(seen) {
					seen = r
					run()
				}
			}
		}
	}()
}

// cmdKeepalive is for a scheduled job: one rotation, one status line, a non-zero exit when the login is gone.
func cmdKeepalive(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute) // a locked Keychain must not hang the scheduled job (and its lock) forever
	defer cancel()
	if isRevoked() {
		return errors.New("the Google login was rejected earlier; run `gmsg login` (nothing was sent to Google)")
	}
	ad, err := loadSession()
	if err != nil {
		return err
	}
	changed, err := keepAlive(ctx, ad)
	if errors.Is(err, errRotateLimited) {
		fmt.Println("rate limited by Google; nothing changed")
		return nil
	}
	if err != nil {
		return err
	}
	if changed {
		fmt.Println("cookies renewed")
	} else {
		fmt.Println("cookies still current")
	}
	return nil
}

func sameCookies(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}
