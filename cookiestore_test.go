package main

import (
	"strings"
	"testing"
)

func TestCookieStoreRoundTrip(t *testing.T) {
	t.Setenv("GMSG_KEYCHAIN_SERVICE", "gmsg-test-"+strings.ReplaceAll(t.Name(), "/", "_"))
	defer deleteCookies()
	if _, err := loadCookies(); err != errNoCookies {
		t.Fatalf("empty store: want errNoCookies, got %v", err)
	}
	in := map[string]string{"SID": "a\"b'c d", "SAPISID": strings.Repeat("x", 9000), "OSID": "é"}
	if err := saveCookies(in); err != nil {
		t.Skipf("keychain unavailable here: %v", err)
	}
	out, err := loadCookies()
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != len(in) || out["SAPISID"] != in["SAPISID"] || out["SID"] != in["SID"] || out["OSID"] != in["OSID"] {
		t.Fatalf("round trip mismatch: %d vs %d entries", len(out), len(in))
	}
	// overwrite
	if err := saveCookies(map[string]string{"SID": "new"}); err != nil {
		t.Fatal(err)
	}
	out, _ = loadCookies()
	if len(out) != 1 || out["SID"] != "new" {
		t.Fatalf("overwrite failed: %v", out)
	}
	if err := deleteCookies(); err != nil {
		t.Fatal(err)
	}
	if _, err := loadCookies(); err != errNoCookies {
		t.Fatalf("after delete: %v", err)
	}
}
