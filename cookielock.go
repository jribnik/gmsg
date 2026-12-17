package main

// Cookie rotation must never run twice at once, and not more often than Google's own pages do (about every ten minutes).
// Two renewals from the same cookie generation (a launchd job and a `gmsg web` starting at the same moment, say) can leave
// one side holding cookies Google has already moved past, and the messaging service then answers 401
// SESSION_COOKIE_INVALID. So every rotation takes a file lock, re-reads the Keychain inside it (to build on the newest
// cookies), and is skipped when one happened less than minRotateGap ago.
//
// The lock and its state files are keyed by the Keychain service name (not by the session file path), so every process that
// shares the same Keychain items shares the same lock: <cache dir>/gmsg/<service>.{lock,rotated,revoked}.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const minRotateGap = 8 * time.Minute

// rotationStateDir is where the lock and timestamps live (GMSG_STATE_DIR overrides it, for tests).
func rotationStateDir() string {
	if d := os.Getenv("GMSG_STATE_DIR"); d != "" {
		return d
	}
	if d, err := os.UserCacheDir(); err == nil {
		return filepath.Join(d, "gmsg")
	}
	return filepath.Join(os.TempDir(), "gmsg-"+strconv.Itoa(os.Getuid()))
}

func stateFile(ext string) string {
	return filepath.Join(rotationStateDir(), strings.NewReplacer("/", "_", "\\", "_").Replace(keychainService())+"."+ext)
}

// lockRotation takes the cross-process rotation lock, waiting up to 30 s.
func lockRotation(ctx context.Context) (func(), error) {
	if err := os.MkdirAll(rotationStateDir(), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(stateFile("lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); _ = f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			_ = f.Close()
			return nil, err
		}
		if time.Now().After(deadline) {
			_ = f.Close()
			return nil, errors.New("another gmsg is renewing the cookies")
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func lastRotation() time.Time {
	b, err := os.ReadFile(stateFile("rotated"))
	if err != nil {
		return time.Time{}
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(n, 0)
}

// rotatedRecently: a timestamp in the future (clock stepped back, restored backup) counts as stale, never as "just rotated".
func rotatedRecently() bool {
	d := time.Since(lastRotation())
	return d >= 0 && d < minRotateGap
}

func markRotation() {
	_ = os.MkdirAll(rotationStateDir(), 0o700)
	_ = os.WriteFile(stateFile("rotated"), []byte(strconv.FormatInt(time.Now().Unix(), 10)), 0o600)
}

// A login Google has rejected stays rejected: remember it so the keepalive job does not hammer Google every ten minutes
// with dead cookies. `gmsg login` / `gmsg pair` clear it.
func markRevoked() {
	_ = os.MkdirAll(rotationStateDir(), 0o700)
	_ = os.WriteFile(stateFile("revoked"), []byte("1"), 0o600)
}
func clearRevoked() { _ = os.Remove(stateFile("revoked")) }
func isRevoked() bool {
	_, err := os.Stat(stateFile("revoked"))
	return err == nil
}

var cookie401Re = regexp.MustCompile(`(?i)\bhttp 401\b|status_code=401`)

// isCookie401 recognises the failure of a listen request because Google rejected the login cookies.
func isCookie401(err error) bool { return err != nil && cookie401Re.MatchString(err.Error()) }
