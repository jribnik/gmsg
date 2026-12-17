package main

// GIF search for the composer, through GIPHY. (Tenor, which Google Messages itself uses, closed its public API on
// 2026-06-30 and issues no new keys.) The browser never talks to GIPHY: this server does, with an API key kept in the
// Keychain (`gmsg set-giphy-key`) or GMSG_GIPHY_KEY, and serves the pictures back through /api/gifimg. Only https URLs on
// giphy.com hosts are fetched, over the same public-addresses-only dialer as link previews; the key never appears in a
// response, an error or a log line. Picking a GIF stages it in the attachment tray like any other file, so it is sent (or
// not) by the normal send button.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	giphyBase       = "https://api.giphy.com/v1"
	gifAccount      = "giphy-key"
	gifPageSize     = 24
	gifMaxPreview   = 2 << 20
	gifMaxFull      = 15 << 20
	gifsPerMinute   = 90
	gifImgTimeout   = 40 * time.Second
	gifSearchLength = 100
)

type gifClient struct {
	allowHTTP bool // tests only: the fake GIPHY runs on plain http
	base      string
	client    *http.Client
	key       func() string          // "" when no key is configured
	hostOK    func(host string) bool // which hosts may be fetched for pictures
}

func newGifClient() *gifClient {
	tr := &http.Transport{Proxy: nil, DialContext: safeDial, TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 10 * time.Second, DisableKeepAlives: true}
	g := &gifClient{base: giphyBase, key: giphyKey, hostOK: giphyHost}
	g.client = &http.Client{Transport: tr, Timeout: gifImgTimeout, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 {
			return errors.New("too many redirects")
		}
		req.Header.Del("Referer") // Go would send the previous URL, and the API URL carries the key
		if !g.okURL(req.URL.String()) {
			return errors.New("redirect to a host that is not allowed")
		}
		return nil
	}}
	return g
}

func giphyHost(h string) bool {
	h = strings.ToLower(h)
	return h == "giphy.com" || strings.HasSuffix(h, ".giphy.com")
}

// giphyKey reads the API key from the environment or the Keychain.
func giphyKey() string {
	if k := strings.TrimSpace(os.Getenv("GMSG_GIPHY_KEY")); k != "" {
		return k
	}
	k, err := kcRead(gifAccount)
	if err != nil {
		return ""
	}
	return k
}

// cmdSetGiphyKey stores a GIPHY API key (read from stdin, so it never shows up in a process listing or shell history).
func cmdSetGiphyKey() error {
	fmt.Fprintln(os.Stderr, "Paste the GIPHY API key and press Enter (it is stored in the macOS Keychain):")
	b, err := io.ReadAll(io.LimitReader(os.Stdin, 4096))
	if err != nil {
		return err
	}
	k := strings.TrimSpace(string(b))
	if k == "" || strings.ContainsAny(k, " \t\r\n\"'\\") || len(k) > 200 {
		return errors.New("that does not look like an API key")
	}
	if err := kcWrite(gifAccount, k); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "Stored. GIF search is now available in `gmsg web`.")
	return nil
}

type gifView struct {
	ID      string `json:"id"`
	Desc    string `json:"desc,omitempty"`
	W       int    `json:"w"`
	H       int    `json:"h"`
	Preview string `json:"preview"` // picture URL (fetched through /api/gifimg)
	Full    string `json:"full"`
}

type gifPage struct {
	Configured bool      `json:"configured"`
	Results    []gifView `json:"results,omitempty"`
	Next       string    `json:"next,omitempty"`
}

var errGifUpstream = errors.New("GIF search is unavailable right now")

func (g *gifClient) search(ctx context.Context, q, pos string) (gifPage, error) {
	key := g.key()
	if key == "" {
		return gifPage{}, nil
	}
	endpoint := "/gifs/trending"
	v := url.Values{"api_key": {key}, "limit": {strconv.Itoa(gifPageSize)}, "rating": {"pg-13"}}
	if q != "" {
		endpoint = "/gifs/search"
		v.Set("q", q)
		v.Set("lang", "en")
	}
	if pos != "" {
		if n, err := strconv.Atoi(pos); err == nil && n > 0 && n < 5000 {
			v.Set("offset", strconv.Itoa(n))
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.base+endpoint+"?"+v.Encode(), nil)
	if err != nil {
		return gifPage{}, errGifUpstream
	}
	resp, err := g.client.Do(req)
	if err != nil { // the error text could carry the URL (and with it the key): never pass it on
		return gifPage{}, errGifUpstream
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return gifPage{}, fmt.Errorf("%w (HTTP %d)", errGifUpstream, resp.StatusCode)
	}
	type rendition struct {
		URL    string `json:"url"`
		Width  string `json:"width"`
		Height string `json:"height"`
	}
	var raw struct {
		Data []struct {
			ID     string               `json:"id"`
			Title  string               `json:"title"`
			Images map[string]rendition `json:"images"`
		} `json:"data"`
		Pagination struct {
			Offset int `json:"offset"`
			Count  int `json:"count"`
			Total  int `json:"total_count"`
		} `json:"pagination"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&raw); err != nil {
		return gifPage{}, errGifUpstream
	}
	out := gifPage{Configured: true}
	if next := raw.Pagination.Offset + raw.Pagination.Count; raw.Pagination.Count > 0 && next < raw.Pagination.Total && next < 5000 {
		out.Next = strconv.Itoa(next)
	}
	for _, r := range raw.Data {
		prev := r.Images["fixed_width_small"]
		if prev.URL == "" {
			prev = r.Images["fixed_width"]
		}
		full := r.Images["downsized"] // under 2 MB: right for MMS
		if full.URL == "" {
			full = r.Images["fixed_width"]
		}
		if prev.URL == "" || full.URL == "" || !g.okURL(prev.URL) || !g.okURL(full.URL) {
			continue
		}
		w, _ := strconv.Atoi(prev.Width)
		h, _ := strconv.Atoi(prev.Height)
		out.Results = append(out.Results, gifView{ID: clip(r.ID, 40), Desc: clip(r.Title, 120), W: w, H: h, Preview: prev.URL, Full: full.URL})
	}
	return out, nil
}

// okURL: https (or http only for a test host) and an allowed host, no credentials, ordinary port.
func (g *gifClient) okURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || len(raw) > 1024 {
		return false
	}
	if u.Scheme != "https" && !(g.allowHTTP && u.Scheme == "http") {
		return false
	}
	if p := u.Port(); p != "" && !(g.allowHTTP || p == "443") {
		return false
	}
	return g.hostOK(strings.ToLower(u.Hostname()))
}

func (g *gifClient) fetch(ctx context.Context, raw string, limit int64) ([]byte, error) {
	if !g.okURL(raw) {
		return nil, errors.New("not an allowed picture address")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "image/gif,image/*")
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, errGifUpstream
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errGifUpstream
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("picture too large")
	}
	if ct := http.DetectContentType(data); ct != "image/gif" && ct != "image/webp" && ct != "image/png" {
		return nil, errors.New("not a picture")
	}
	return data, nil
}

func (s *webServer) allowGif() bool { return s.allow(&s.gifReqs, gifsPerMinute) }

func (s *webServer) handleGifs(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	pos := r.URL.Query().Get("pos")
	if len(q) > gifSearchLength || len(pos) > 100 || strings.ContainsAny(pos, "&=?#\r\n ") {
		writeErr(w, http.StatusBadRequest, "bad search")
		return
	}
	if !s.allowGif() {
		writeErr(w, http.StatusTooManyRequests, "too many requests, wait a minute")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	page, err := s.gif.search(ctx, q, pos)
	if err != nil {
		logWebErr("gifs", err)
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *webServer) handleGifImg(w http.ResponseWriter, r *http.Request) {
	raw := r.URL.Query().Get("u")
	limit := int64(gifMaxPreview)
	if r.URL.Query().Get("full") == "1" {
		limit = gifMaxFull
	}
	if !s.allowGif() {
		writeErr(w, http.StatusTooManyRequests, "too many requests, wait a minute")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gifImgTimeout)
	defer cancel()
	select {
	case s.gifSem <- struct{}{}:
		defer func() { <-s.gifSem }()
	case <-ctx.Done():
		writeErr(w, http.StatusServiceUnavailable, "busy, try again")
		return
	}
	data, err := s.gif.fetch(ctx, raw, limit)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	w.Header().Set("Content-Type", http.DetectContentType(data))
	_, _ = w.Write(data)
}
