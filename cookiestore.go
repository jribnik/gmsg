package main

// Google-account sessions carry Google login cookies. They are credentials, so they never go into session.json: they
// live in the macOS Keychain, written through `security -i` (commands on stdin, so the secret never appears in a
// process listing) and read through `security find-generic-password -w`. `security -i` cuts a command line at about 4 KB,
// so the cookie blob (base64 of a JSON map) is stored in 2 KB pieces.
//
// Format v2 (atomic): a write picks a new generation number, stores the pieces under accounts "google-cookies.<gen>.<i>",
// and only then flips the pointer item "google-cookies" to "v2:<gen>:<pieces>:<sha256 of the blob>" in one write. A reader
// follows the pointer and verifies the checksum, so it sees either the old set or the new set, never a mix (and a torn or
// concurrent write is detected, not trusted). The previous generation is deleted afterwards. The generation also orders
// writers: a process only adopts a stored set that is newer than its own.
//
// Format v1 (legacy, read-only): pointer = the piece count, pieces "google-cookies.<i>". It is still readable so an
// existing install keeps working; the first write converts it.
//
// GMSG_KEYCHAIN_SERVICE overrides the service name (the tests do).
//
// Note on trust: the items are created by /usr/bin/security, so any process running as the user can read them with that
// same tool without a prompt. The Keychain here protects against disk/backup exposure, not against same-user malware.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	keychainAccount = "google-cookies"
	cookiePieceLen  = 2000
	kcTimeout       = 15 * time.Second // a locked keychain makes `security` wait for a GUI unlock: never block forever
)

// keychainService is "gmsg" unless GMSG_KEYCHAIN_SERVICE names another one. The name is pasted into a `security -i` script, so
// anything but a plain identifier (a space or newline would add arguments or commands) is refused outright.
func keychainService() string {
	s := os.Getenv("GMSG_KEYCHAIN_SERVICE")
	if s == "" {
		return "gmsg"
	}
	if !serviceNameRe.MatchString(s) {
		fmt.Fprintln(os.Stderr, "GMSG_KEYCHAIN_SERVICE may only contain letters, digits, '.', '_' and '-' (max 200)")
		os.Exit(2)
	}
	return s
}

var serviceNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,200}$`)

var (
	errNoCookies      = errors.New("no cookies stored")
	errCookiesCorrupt = errors.New("the stored cookies are unreadable or incomplete")
)

func kcRead(account string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), kcTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/security", "find-generic-password", "-s", keychainService(), "-a", account, "-w").Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 44 { // errSecItemNotFound
			return "", errNoCookies
		}
		return "", errors.New("keychain read failed") // never echo output: it may be the secret
	}
	return strings.TrimSpace(string(out)), nil
}

func kcWrite(account, value string) error {
	ctx, cancel := context.WithTimeout(context.Background(), kcTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/security", "-i")
	cmd.Stdin = strings.NewReader(fmt.Sprintf("add-generic-password -U -s %s -a %s -w %s\n", keychainService(), account, value))
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil || strings.Contains(out.String(), "returned") || strings.Contains(out.String(), "security:") {
		return errors.New("keychain write failed") // never echo output: it may contain the secret
	}
	return nil
}

// kcDelete removes one item and reports whether it existed.
func kcDelete(account string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), kcTimeout)
	defer cancel()
	return exec.CommandContext(ctx, "/usr/bin/security", "delete-generic-password", "-s", keychainService(), "-a", account).Run() == nil
}

func pieceAccount(gen int64, i int) string { return fmt.Sprintf("%s.%d.%d", keychainAccount, gen, i) }
func legacyAccount(i int) string           { return fmt.Sprintf("%s.%d", keychainAccount, i) }

type pointer struct {
	v2     bool
	gen    int64
	pieces int
	sum    string
}

func parsePointer(s string) (pointer, bool) {
	if strings.HasPrefix(s, "v2:") {
		f := strings.Split(s, ":")
		if len(f) != 4 {
			return pointer{}, false
		}
		gen, e1 := strconv.ParseInt(f[1], 10, 64)
		n, e2 := strconv.Atoi(f[2])
		if e1 != nil || e2 != nil || gen <= 0 || n < 1 || n > 200 || len(f[3]) != 64 {
			return pointer{}, false
		}
		return pointer{v2: true, gen: gen, pieces: n, sum: f[3]}, true
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 100 {
		return pointer{}, false
	}
	return pointer{pieces: n}, true
}

func decodeBlob(b64 string) (map[string]string, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, errCookiesCorrupt
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, errCookiesCorrupt
	}
	if len(m) == 0 {
		return nil, errNoCookies
	}
	return m, nil
}

// loadCookiesGen returns the stored cookies and their generation (0 for the legacy format). A read that races a writer is
// retried; a set that never verifies is reported as corrupt, never returned.
func loadCookiesGen() (map[string]string, int64, error) {
	var lastErr error = errCookiesCorrupt
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			time.Sleep(150 * time.Millisecond)
		}
		ps, err := kcRead(keychainAccount)
		if err != nil {
			return nil, 0, err // not found, or the keychain itself failed
		}
		p, ok := parsePointer(ps)
		if !ok {
			lastErr = errCookiesCorrupt
			continue
		}
		var b strings.Builder
		complete := true
		for i := 0; i < p.pieces; i++ {
			acct := legacyAccount(i)
			if p.v2 {
				acct = pieceAccount(p.gen, i)
			}
			piece, err := kcRead(acct)
			if err != nil {
				complete = false
				lastErr = errCookiesCorrupt
				break
			}
			b.WriteString(piece)
		}
		if !complete {
			continue
		}
		if p.v2 {
			sum := sha256.Sum256([]byte(b.String()))
			if hex.EncodeToString(sum[:]) != p.sum {
				lastErr = errCookiesCorrupt
				continue
			}
		}
		m, err := decodeBlob(b.String())
		if err != nil {
			return nil, 0, err
		}
		return m, p.gen, nil
	}
	return nil, 0, lastErr
}

// loadCookies returns the stored Google cookies, or errNoCookies when there are none (a QR-paired session).
func loadCookies() (map[string]string, error) {
	m, _, err := loadCookiesGen()
	return m, err
}

// saveCookies stores the cookies as a new generation and returns that generation.
func saveCookiesGen(m map[string]string) (int64, error) {
	raw, err := json.Marshal(m)
	if err != nil {
		return 0, err
	}
	enc := base64.StdEncoding.EncodeToString(raw)
	var pieces []string
	for rest := enc; len(rest) > 0; {
		k := min(cookiePieceLen, len(rest))
		pieces = append(pieces, rest[:k])
		rest = rest[k:]
	}
	if len(pieces) == 0 {
		return 0, errors.New("nothing to store")
	}
	gen := time.Now().UnixNano()
	if old, err := kcRead(keychainAccount); err == nil { // never reuse or go below the current generation
		if p, ok := parsePointer(old); ok && p.v2 && gen <= p.gen {
			gen = p.gen + 1
		}
	}
	if err := kcWrite(keychainAccount+".next", strconv.FormatInt(gen, 10)); err != nil { // lets deleteCookies find orphans of a crash
		return 0, err
	}
	for i, p := range pieces {
		if err := kcWrite(pieceAccount(gen, i), p); err != nil {
			dropGeneration(gen, i+1)
			return 0, err
		}
	}
	sum := sha256.Sum256([]byte(enc))
	oldPtr, oldErr := kcRead(keychainAccount)
	if err := kcWrite(keychainAccount, fmt.Sprintf("v2:%d:%d:%s", gen, len(pieces), hex.EncodeToString(sum[:]))); err != nil { // the commit
		dropGeneration(gen, len(pieces))
		return 0, err
	}
	if oldErr == nil { // the previous set is no longer reachable: remove it
		if p, ok := parsePointer(oldPtr); ok {
			if p.v2 {
				dropGeneration(p.gen, p.pieces)
			} else {
				for i := 0; i < p.pieces; i++ {
					kcDelete(legacyAccount(i))
				}
			}
		}
	}
	return gen, nil
}

func saveCookies(m map[string]string) error {
	_, err := saveCookiesGen(m)
	return err
}

func dropGeneration(gen int64, pieces int) {
	for i := 0; i < pieces; i++ {
		kcDelete(pieceAccount(gen, i))
	}
}

// deleteCookies removes every stored cookie item, including the pieces of an interrupted write.
func deleteCookies() error {
	if ps, err := kcRead(keychainAccount); err == nil {
		if p, ok := parsePointer(ps); ok {
			if p.v2 {
				dropGeneration(p.gen, p.pieces)
			} else {
				for i := 0; i < p.pieces; i++ {
					kcDelete(legacyAccount(i))
				}
			}
		}
	}
	if ns, err := kcRead(keychainAccount + ".next"); err == nil { // an unfinished write left pieces behind
		if gen, err := strconv.ParseInt(ns, 10, 64); err == nil {
			for i := 0; kcDelete(pieceAccount(gen, i)); i++ {
			}
		}
	}
	for i := 0; kcDelete(legacyAccount(i)); i++ { // legacy pieces whose count item was lost
	}
	kcDelete(keychainAccount + ".next")
	kcDelete(keychainAccount)
	return nil
}
