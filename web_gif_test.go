package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

var gifBytes = append([]byte("GIF89a"), bytes.Repeat([]byte{0}, 40)...)

// gifTestServer wires a fake Giphy (API + pictures on one local server) into a web server.
func gifTestServer(t *testing.T, key string, giphy http.HandlerFunc) (host string, upstream *httptest.Server) {
	t.Helper()
	upstream = httptest.NewServer(giphy)
	t.Cleanup(upstream.Close)
	s, _, h := testServer(t, &fakeBE{})
	uh := strings.TrimPrefix(upstream.URL, "http://")
	s.gif = &gifClient{allowHTTP: true, base: upstream.URL, client: upstream.Client(), key: func() string { return key },
		hostOK: func(host string) bool { return host == strings.Split(uh, ":")[0] }}
	return h, upstream
}

func getJSON(t *testing.T, host, path string) (*http.Response, string) {
	return do(t, "GET", "http://"+host+path, map[string]string{"X-Gmsg-Token": testToken}, "")
}

func TestGifSearchNeedsAKey(t *testing.T) {
	host, _ := gifTestServer(t, "", func(w http.ResponseWriter, r *http.Request) { t.Error("upstream must not be called without a key") })
	resp, body := getJSON(t, host, "/api/gifs?q=cat")
	if resp.StatusCode != 200 || !strings.Contains(body, `"configured":false`) {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
}

func TestGifSearchMapsResultsAndNeverLeaksTheKey(t *testing.T) {
	var gotPath, gotQ, gotKey, gotOffset string
	var up *httptest.Server
	host, up := gifTestServer(t, "SECRETKEY123", func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQ, gotKey, gotOffset = r.URL.Path, r.URL.Query().Get("q"), r.URL.Query().Get("api_key"), r.URL.Query().Get("offset")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"pagination":{"offset":0,"count":2,"total_count":100},"data":[
		 {"id":"1","title":"a cat","images":{"fixed_width_small":{"url":"` + up.URL + `/t1.gif","width":"100","height":"56"},"downsized":{"url":"` + up.URL + `/f1.gif","width":"498","height":"280"}}},
		 {"id":"2","title":"evil","images":{"fixed_width_small":{"url":"http://evil.example/t2.gif","width":"100","height":"56"},"downsized":{"url":"http://evil.example/f2.gif"}}}]}`))
	})
	resp, body := getJSON(t, host, "/api/gifs?q=funny+cat&pos=48")
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	if gotPath != "/gifs/search" || gotOffset != "48" || gotQ != "funny cat" || gotKey != "SECRETKEY123" {
		t.Fatalf("upstream got path=%s q=%q keyOK=%v", gotPath, gotQ, gotKey == "SECRETKEY123")
	}
	if strings.Contains(body, "SECRETKEY123") {
		t.Fatal("key leaked into the response")
	}
	if !strings.Contains(body, `"a cat"`) || strings.Contains(body, "evil") {
		t.Fatalf("results not filtered by host: %s", body)
	}
	if !strings.Contains(body, `"w":100`) || !strings.Contains(body, `"next":"2"`) {
		t.Fatalf("%s", body)
	}
	getJSON(t, host, "/api/gifs") // no query: featured
	if gotPath != "/gifs/trending" {
		t.Fatalf("empty search should use /gifs/trending, got %s", gotPath)
	}
}

func TestGifUpstreamFailureDoesNotLeakTheKey(t *testing.T) {
	host, _ := gifTestServer(t, "SECRETKEY123", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403) })
	resp, body := getJSON(t, host, "/api/gifs?q=x")
	if resp.StatusCode != 502 || strings.Contains(body, "SECRETKEY123") {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
}

func TestGifSearchValidation(t *testing.T) {
	host, _ := gifTestServer(t, "k", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{}`)) })
	for _, p := range []string{"/api/gifs?q=" + strings.Repeat("a", 200), "/api/gifs?pos=a%26api_key%3Dx", "/api/gifs?pos=" + strings.Repeat("a", 200)} {
		if resp, _ := getJSON(t, host, p); resp.StatusCode != 400 {
			t.Errorf("%s: want 400, got %d", p, resp.StatusCode)
		}
	}
	if resp, _ := do(t, "GET", "http://"+host+"/api/gifs", nil, ""); resp.StatusCode != 401 {
		t.Errorf("no token: %d", resp.StatusCode)
	}
}

func TestGifImgServesOnlyGifsFromAllowedHosts(t *testing.T) {
	var up *httptest.Server
	host, up := gifTestServer(t, "k", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok.gif":
			w.Write(gifBytes)
		case "/page.gif":
			w.Write([]byte("<html><script>alert(1)</script></html>"))
		case "/big.gif":
			w.Write(append(append([]byte(nil), gifBytes...), bytes.Repeat([]byte{1}, gifMaxPreview+10)...))
		}
	})
	get := func(u string) (*http.Response, string) {
		return getJSON(t, host, "/api/gifimg?u="+url.QueryEscape(u))
	}
	if resp, body := get(up.URL + "/ok.gif"); resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/gif" || !strings.HasPrefix(body, "GIF89a") {
		t.Fatalf("ok.gif: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if resp, _ := get(up.URL + "/page.gif"); resp.StatusCode != 502 {
		t.Errorf("html served as a picture: %d", resp.StatusCode)
	}
	if resp, _ := get(up.URL + "/big.gif"); resp.StatusCode != 502 {
		t.Errorf("oversize preview not refused: %d", resp.StatusCode)
	}
	if resp, _ := get("http://evil.example/x.gif"); resp.StatusCode != 502 {
		t.Errorf("foreign host fetched: %d", resp.StatusCode)
	}
	if resp, _ := get("file:///etc/passwd"); resp.StatusCode != 502 {
		t.Errorf("file URL accepted: %d", resp.StatusCode)
	}
}

func TestGiphyHostAllowlist(t *testing.T) {
	for h, want := range map[string]bool{"media1.giphy.com": true, "i.giphy.com": true, "giphy.com": true, "evil-giphy.com": false, "giphy.com.evil.example": false, "127.0.0.1": false} {
		if giphyHost(h) != want {
			t.Errorf("%s: want %v", h, want)
		}
	}
	g := newGifClient()
	for raw, want := range map[string]bool{"https://media1.giphy.com/a.gif": true, "http://media1.giphy.com/a.gif": false, "https://user@media1.giphy.com/a.gif": false, "https://evil.example/a.gif": false} {
		if g.okURL(raw) != want {
			t.Errorf("%s: want %v", raw, want)
		}
	}
}

func TestGifRequestsAreRateLimited(t *testing.T) {
	host, _ := gifTestServer(t, "", func(w http.ResponseWriter, r *http.Request) {})
	last := 0
	for i := 0; i < gifsPerMinute+3; i++ {
		resp, _ := getJSON(t, host, "/api/gifs?q=x")
		last = resp.StatusCode
	}
	if last != 429 {
		t.Fatalf("want 429, got %d", last)
	}
}

func TestGifRedirectsCannotLeaveGiphyOrCarryTheKeyInTheReferer(t *testing.T) {
	var leaked string
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked = r.Header.Get("Referer") }))
	defer evil.Close()
	var up *httptest.Server
	up = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, evil.URL+"/x.gif", http.StatusFound) }))
	defer up.Close()
	uh := strings.Split(strings.TrimPrefix(up.URL, "http://"), ":")[0]
	g := &gifClient{allowHTTP: true, base: up.URL, key: func() string { return "SECRETKEY123" }, hostOK: func(h string) bool { return h == uh }}
	tr := &http.Transport{}
	g.client = &http.Client{Transport: tr, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		req.Header.Del("Referer")
		if !g.okURL(req.URL.String()) {
			return errors.New("redirect to a host that is not allowed")
		}
		return nil
	}}
	// 127.0.0.1 and localhost are both loopback: make the redirect target a different host name than the allowed one
	redirected := strings.Replace(evil.URL, "127.0.0.1", "localhost", 1)
	up.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirected+"/x.gif", http.StatusFound)
	})
	if _, err := g.search(context.Background(), "cat", ""); err == nil {
		t.Fatal("a redirect off the allowed host was followed")
	}
	if strings.Contains(leaked, "SECRETKEY123") {
		t.Fatal("the key reached another host in the Referer")
	}
	// and the production client enforces the same rules
	prod := newGifClient()
	for raw, want := range map[string]bool{
		"https://media1.giphy.com/a.gif": true, "https://MEDIA1.GIPHY.COM/a.gif": true, "https://media1.giphy.com:443/a.gif": true,
		"https://media1.giphy.com:8443/a.gif": false, "http://media1.giphy.com/a.gif": false, "http://MEDIA.GIPHY.COM/a.gif": false,
		"http://giphy.com/a.gif": false,
	} {
		if prod.okURL(raw) != want {
			t.Errorf("%s: want %v", raw, want)
		}
	}
}
