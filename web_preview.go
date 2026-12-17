package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"
)

// Link previews. The phone does not sync previews, so the server fetches the page itself. That makes this the one place
// where text from strangers can make this machine open a connection, so it is deliberately narrow:
//   - only http/https on ports 80/443, no credentials in the URL;
//   - every connection (including redirects) goes through a dialer that resolves the name itself and refuses anything
//     that is not a public internet address (loopback, private, link-local, CGNAT/Tailscale, multicast, ...), then
//     connects to the address it checked, so DNS rebinding cannot swap it afterwards;
//   - no proxy, no cookies, at most 4 redirects, 8 s, 512 KiB of HTML read, HTML only;
//   - the preview image is proxied through here (the page never contacts the site) but only for an image URL a
//     preview just returned, at most 2 MiB, and only if it really is a JPEG/PNG/GIF/WebP.
//
// Opening a link reveals your IP to its owner and can trigger tracking, so the page asks per link unless started with
// --auto-previews.

type previewView struct {
	URL   string `json:"url"`
	Title string `json:"title,omitempty"`
	Desc  string `json:"desc,omitempty"`
	Site  string `json:"site,omitempty"`
	Image bool   `json:"image,omitempty"`
}

type previewEntry struct {
	v      previewView
	imgURL string
	failed bool
	at     time.Time
}

type previewer struct {
	mu     sync.Mutex
	cache  map[string]previewEntry
	images map[string]string // preview URL -> image URL
	sem    chan struct{}
	client *http.Client
	now    func() time.Time
}

const (
	previewMaxHTML  = 512 << 10
	previewMaxImage = 2 << 20
	previewHitTTL   = time.Hour
	previewMissTTL  = 10 * time.Minute
	previewMaxKeep  = 300
)

var blockedV4 = mustPrefixes("0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
	"192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
	"224.0.0.0/4", "240.0.0.0/4")

// IPv6: only global unicast (2000::/3) is considered, which already excludes ::/96 and ::ffff:0:0/96 (IPv4-compatible and
// -mapped forms), NAT64 (64:ff9b::/96 and 64:ff9b:1::/48), fec0::/10, fc00::/7, fe80::/10 and multicast. Inside 2000::/3 the
// tunnelling and special-purpose blocks are refused too: 6to4 and Teredo embed an IPv4 address a gateway could reach.
var blockedV6 = mustPrefixes("2001::/32", "2001:2::/48", "2001:10::/28", "2001:20::/28", "2001:db8::/32", "2002::/16", "3fff::/20")

func mustPrefixes(ps ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(ps))
	for i, p := range ps {
		out[i] = netip.MustParsePrefix(p)
	}
	return out
}

var globalV6 = netip.MustParsePrefix("2000::/3")

// publicIP reports whether a is an address on the public internet (allowlist for IPv6, blocklist of reserved ranges for IPv4).
func publicIP(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() {
		return false
	}
	if a.Is4() {
		for _, p := range blockedV4 {
			if p.Contains(a) {
				return false
			}
		}
		return true
	}
	if !globalV6.Contains(a) {
		return false
	}
	for _, p := range blockedV6 {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// safeDial resolves host itself and connects only to a public address it has just checked.
func safeDial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{ip}
	} else {
		rs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		ips = rs
	}
	if len(ips) == 0 {
		return nil, errors.New("no address")
	}
	for _, ip := range ips { // one private answer taints the name
		if !publicIP(ip) {
			return nil, fmt.Errorf("refusing non-public address")
		}
	}
	var last error
	d := net.Dialer{Timeout: 5 * time.Second}
	for _, ip := range ips {
		c, err := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return c, nil
		}
		last = err
	}
	return nil, last
}

func newPreviewer() *previewer {
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           safeDial,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 6 * time.Second,
		DisableKeepAlives:     true,
	}
	return &previewer{
		cache: map[string]previewEntry{}, images: map[string]string{}, sem: make(chan struct{}, 3), now: time.Now,
		client: &http.Client{
			Transport: tr, Timeout: 8 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 4 {
					return errors.New("too many redirects")
				}
				return checkPreviewURL(req.URL)
			},
		},
	}
}

func checkPreviewURL(u *url.URL) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("scheme")
	}
	if u.User != nil || u.Hostname() == "" || len(u.String()) > 2048 {
		return errors.New("url")
	}
	if p := u.Port(); p != "" && p != "80" && p != "443" {
		return errors.New("port")
	}
	return nil
}

func (p *previewer) get(ctx context.Context, rawURL string, accept string, limit int64) (*http.Response, io.Reader, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, nil, err
	}
	if err := checkPreviewURL(u); err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; gmsg-web link preview)")
	req.Header.Set("Accept", accept)
	req.Header.Set("Accept-Language", "en")
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		return nil, nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	return resp, io.LimitReader(resp.Body, limit), nil
}

func (p *previewer) lookup(key string) (previewEntry, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.cache[key]
	if !ok {
		return e, false
	}
	ttl := previewHitTTL
	if e.failed {
		ttl = previewMissTTL
	}
	if p.now().Sub(e.at) > ttl {
		delete(p.cache, key)
		return previewEntry{}, false
	}
	return e, true
}

func (p *previewer) store(key string, e previewEntry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.cache) >= previewMaxKeep {
		p.cache, p.images = map[string]previewEntry{}, map[string]string{}
	}
	p.cache[key] = e
	if e.imgURL != "" {
		p.images[key] = e.imgURL
	}
}

// Preview returns (view, true) for a page with something to show; (zero, false) otherwise. Errors are cached as misses.
func (p *previewer) Preview(ctx context.Context, rawURL string) (previewView, bool) {
	if e, ok := p.lookup(rawURL); ok {
		return e.v, !e.failed
	}
	select {
	case p.sem <- struct{}{}:
		defer func() { <-p.sem }()
	case <-ctx.Done():
		return previewView{}, false
	}
	if e, ok := p.lookup(rawURL); ok {
		return e.v, !e.failed
	}
	e := previewEntry{at: p.now(), failed: true}
	resp, body, err := p.get(ctx, rawURL, "text/html,application/xhtml+xml", previewMaxHTML)
	if err == nil {
		defer resp.Body.Close()
		if ct := strings.ToLower(resp.Header.Get("Content-Type")); strings.Contains(ct, "html") {
			if v, img := parsePreview(body, resp.Request.URL); v.Title != "" || v.Desc != "" {
				v.URL, e.v, e.imgURL, e.failed = rawURL, v, img, false
				v.Image = img != ""
				e.v = v
			}
		}
	}
	p.store(rawURL, e)
	return e.v, !e.failed
}

func (p *previewer) allowImage(pageURL, imgURL string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.images) >= previewMaxKeep*4 {
		p.images = map[string]string{}
	}
	if _, set := p.images[pageURL]; !set { // the first permission stands: a later message cannot swap the picture for this page
		p.images[pageURL] = imgURL
	}
}

// Image fetches the preview image of a page that Preview has already described.
func (p *previewer) Image(ctx context.Context, pageURL string) ([]byte, string, error) {
	p.mu.Lock()
	img := p.images[pageURL]
	p.mu.Unlock()
	if img == "" {
		return nil, "", errNoMedia
	}
	select {
	case p.sem <- struct{}{}:
		defer func() { <-p.sem }()
	case <-ctx.Done():
		return nil, "", ctx.Err()
	}
	resp, body, err := p.get(ctx, img, "image/*", previewMaxImage+1)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(body)
	if err != nil || len(data) > previewMaxImage {
		return nil, "", errors.New("image too large or unreadable")
	}
	ct := http.DetectContentType(data)
	if !inlineImage[ct] {
		return nil, "", errNoMedia
	}
	return data, ct, nil
}

func parsePreview(r io.Reader, base *url.URL) (previewView, string) {
	var v previewView
	var img, ogTitle, ogSite, ogDesc, desc, title string
	z := html.NewTokenizer(r)
	inTitle := false
loop:
	for {
		switch z.Next() {
		case html.ErrorToken:
			break loop
		case html.EndTagToken:
			if n, _ := z.TagName(); string(n) == "head" {
				break loop
			}
			inTitle = false
		case html.TextToken:
			if inTitle && title == "" {
				title = strings.TrimSpace(string(z.Text()))
			}
		case html.StartTagToken, html.SelfClosingTagToken:
			name, hasAttr := z.TagName()
			switch string(name) {
			case "body":
				break loop
			case "title":
				inTitle = true
			case "meta":
				if !hasAttr {
					continue
				}
				var key, content string
				for {
					k, val, more := z.TagAttr()
					switch string(k) {
					case "property", "name":
						key = strings.ToLower(string(val))
					case "content":
						content = string(val)
					}
					if !more {
						break
					}
				}
				content = strings.TrimSpace(content)
				switch key {
				case "og:title", "twitter:title":
					if ogTitle == "" {
						ogTitle = content
					}
				case "og:description", "twitter:description":
					if ogDesc == "" {
						ogDesc = content
					}
				case "description":
					desc = content
				case "og:site_name":
					ogSite = content
				case "og:image", "og:image:url", "twitter:image":
					if img == "" {
						img = content
					}
				}
			}
		}
	}
	v.Title = firstNonEmpty(ogTitle, title)
	v.Desc = firstNonEmpty(ogDesc, desc)
	v.Site = firstNonEmpty(ogSite, strings.TrimPrefix(base.Hostname(), "www."))
	v.Title, v.Desc, v.Site = clip(v.Title, 160), clip(v.Desc, 300), clip(v.Site, 80)
	if img != "" {
		if ref, err := base.Parse(img); err == nil && checkPreviewURL(ref) == nil {
			return v, ref.String()
		}
	}
	return v, ""
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// ---- handlers --------------------------------------------------------------------------------------------------

func (s *webServer) handlePreview(w http.ResponseWriter, r *http.Request) {
	u := r.URL.Query().Get("u")
	if pu, err := url.Parse(u); err != nil || checkPreviewURL(pu) != nil {
		writeErr(w, http.StatusBadRequest, "not a previewable link")
		return
	}
	if !s.allow(&s.previews, webPreviewsPerMinute) {
		writeErr(w, http.StatusTooManyRequests, "too many previews")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	v, ok := s.pv.Preview(ctx, u)
	if !ok {
		writeErr(w, http.StatusNotFound, "no preview")
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *webServer) handlePreviewImage(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	data, ct, err := s.pv.Image(ctx, r.URL.Query().Get("u"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "no image")
		return
	}
	w.Header().Set("Content-Type", ct)
	_, _ = w.Write(data)
}
