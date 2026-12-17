package main

import (
	"context"
	"net/netip"
	"net/url"
	"strings"
	"testing"
)

func TestPublicIPRejectsEverythingInternal(t *testing.T) {
	for _, bad := range []string{
		"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "100.100.100.100", // Tailscale
		"0.0.0.0", "224.0.0.1", "255.255.255.255", "198.18.0.1", "240.0.0.1", "::1", "fe80::1", "fc00::1", "::", "::ffff:127.0.0.1", "::ffff:10.0.0.1",
		// from the adversarial review: forms that carry an internal IPv4 address through a gateway or tunnel
		"64:ff9b::c0a8:101", "64:ff9b::a00:1", "64:ff9b:1::a00:1", "2002:c0a8:101::1", "2002:7f00:1::", "2001:0:4136:e378:8000:63bf:3fff:fdd2",
		"::10.0.0.1", "::ffff:0:10.0.0.1", "fec0::1", "0.1.2.3", "192.88.99.1", "192.0.2.1", "198.51.100.7", "203.0.113.9", "2001:db8::1",
	} {
		if publicIP(netip.MustParseAddr(bad)) {
			t.Errorf("%s accepted", bad)
		}
	}
	for _, ok := range []string{"8.8.8.8", "1.1.1.1", "93.184.216.34", "2606:4700:4700::1111"} {
		if !publicIP(netip.MustParseAddr(ok)) {
			t.Errorf("%s refused", ok)
		}
	}
}

func TestSafeDialRefusesLoopbackAndLiterals(t *testing.T) {
	for _, a := range []string{"127.0.0.1:80", "[::1]:443", "10.0.0.1:80", "169.254.169.254:80", "localhost:80"} {
		if c, err := safeDial(context.Background(), "tcp", a); err == nil {
			c.Close()
			t.Errorf("dialed %s", a)
		}
	}
}

func TestCheckPreviewURL(t *testing.T) {
	for u, ok := range map[string]bool{
		"https://example.com/a": true, "http://example.com:80/": true, "https://example.com:443/x": true,
		"ftp://example.com/": false, "file:///etc/passwd": false, "http://user:pw@example.com/": false,
		"http://example.com:8080/": false, "http://example.com:22/": false, "javascript:alert(1)": false, "http:///x": false,
	} {
		pu, err := url.Parse(u)
		if err != nil {
			t.Fatal(err)
		}
		if got := checkPreviewURL(pu) == nil; got != ok {
			t.Errorf("%s: got %v want %v", u, got, ok)
		}
	}
}

func TestParsePreviewReadsOpenGraphThenFallsBack(t *testing.T) {
	base, _ := url.Parse("https://www.example.com/post/1")
	v, img := parsePreview(strings.NewReader(`<html><head><title>Plain title</title>
		<meta name="description" content="  A  plain
		description ">
		<meta property="og:title" content="OG Title"><meta property="og:image" content="/img/p.png">
		<meta property="og:site_name" content="Example"></head><body><meta property="og:title" content="ignored"></body></html>`), base)
	if v.Title != "OG Title" || v.Desc != "A plain description" || v.Site != "Example" || img != "https://www.example.com/img/p.png" {
		t.Fatalf("%+v %q", v, img)
	}
	v, img = parsePreview(strings.NewReader(`<head><title>Only title</title><meta property="og:image" content="http://127.0.0.1:9999/x.png"><meta property="og:image" content="ftp://x/y"></head>`), base)
	if v.Title != "Only title" || v.Site != "example.com" {
		t.Fatalf("%+v %q", v, img)
	}
	if _, img = parsePreview(strings.NewReader(`<head><title>t</title><meta property="og:image" content="javascript:alert(1)"></head>`), base); img != "" {
		t.Fatalf("javascript image accepted: %q", img)
	}
}

func TestPreviewEndpointRejectsInternalTargets(t *testing.T) {
	_, ts, _ := testServer(t, &fakeBE{})
	h := map[string]string{"X-Gmsg-Token": testToken}
	for _, u := range []string{"http://127.0.0.1/", "file:///etc/passwd", "http://localhost:8765/", "http://169.254.169.254/latest/meta-data/", "http://user:p@example.com/"} {
		resp, _ := do(t, "GET", ts.URL+"/api/preview?u="+url.QueryEscape(u), h, "")
		if resp.StatusCode != 400 && resp.StatusCode != 404 {
			t.Errorf("%s -> %d", u, resp.StatusCode)
		}
	}
	if resp, _ := do(t, "GET", ts.URL+"/api/preview?u=https%3A%2F%2Fexample.com", nil, ""); resp.StatusCode != 401 {
		t.Fatalf("no token: %d", resp.StatusCode)
	}
	// image proxy only serves images a preview described
	if resp, _ := do(t, "GET", ts.URL+"/api/preview/image?u="+url.QueryEscape("http://127.0.0.1/x.png"), h, ""); resp.StatusCode != 404 {
		t.Fatalf("image proxy open: %d", resp.StatusCode)
	}
}
