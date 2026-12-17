# gmsg: developer notes

Notes for people (and coding agents) working on this repository. User documentation is in `README.md`.

gmsg is a Go CLI plus a local web client for a phone's Google Messages (SMS/MMS/RCS), built on `libgm` from
`go.mau.fi/mautrix-gmessages` (pinned in `go.mod`). `libgm` is an unofficial, reverse-engineered client of the Messages for
web protocol; Google can break it without notice. If pairing or sending suddenly fails, bump the module first.

## Rules that must hold

- **Never send a message as part of testing.** Tests use the fake backend (`fakeBE` in `web_test.go`). `gmsg send` keeps its
  interactive `yes`; there is deliberately no `--yes` flag. Do not run `pair`, `login` or anything that sends on someone's
  behalf without them asking.
- **Secrets stay out of git, logs and chat.** Session keys live in `session.json` (0600); Google cookies live only in the macOS
  Keychain. Message text, file names, captions and the GIPHY key are never logged or put in error strings.
- **Do not loosen the web security model** (see below): loopback only, Host allowlist, per-run token on every `/api` route,
  same-origin Origin on writes, strict CSP, text nodes only in the page, SSRF-guarded fetchers.
- Sandbox tests: set `HOME`, `GMSG_SESSION`, `GMSG_STATE_DIR` and a throw-away `GMSG_KEYCHAIN_SERVICE` so a test run can never
  touch a real session. Keychain tests skip when the user keychain is unreachable (for example under a temporary `HOME`).

## Layout

| File | Purpose |
|---|---|
| `main.go` | Subcommands, session load/save (`writeFileAtomic`), `connectApp`, `unpair`. |
| `googlepair.go` | Chrome sign-in (two phases), BotGuard token, account pairing, `login`. |
| `cookiestore.go` | Keychain cookie store, format v2 (versioned generations, checksummed pointer written last); v1 readable. |
| `cookierotate.go`, `cookielock.go` | `RotateCookies` keepalive, adoption of newer stored cookies, flock + state files. |
| `web.go` | Server, routes, SSE hub, backend interface (`gmBackend`), views, rate limiting, guards. |
| `web_upload.go`, `web_gif.go`, `web_media.go`, `web_preview.go`, `web_contacts.go` | Attachments, GIPHY, media serving, link previews, contacts. |
| `reactions.go` | Reaction folding (native reactions and SMS-style text reactions onto their target message). |
| `listen.go` | `gmsg listen` JSON records and webhook. |
| `web/` | `index.html`, `app.js` (one IIFE), `app.css`, `theme.js`, favicons; embedded with `go:embed`. |
| `debugmsg.go` | `//go:build debug` only: developer dump commands; never in a normal build. |
| `launchd/` | Example agent for `gmsg keepalive`. |

## Build and test

```sh
go build -o gmsg . && go vet ./... && go test -race ./...
GMSG_CHROME_TEST=1 go test -run 'Browser|PlainLaunch|TwoPhase|DebugPort' ./...   # opt-in headless Chrome tests
go build -tags debug -o gmsg-debug .                                            # adds debugmsg / debugpage / debugcontacts
```

Add `-v` as the LAST argument of a subcommand for libgm debug logs on stderr.

## Protocol facts worth knowing

- Incoming texts arrive as `*libgm.WrappedMessage`; incoming means `MessageStatus.Status >= 100`. Timestamps are microseconds.
- libgm never emits `ClientReady`; `connectApp` waits `connectSettle` after the long poll starts.
- Sending to a number: `GetOrCreateConversation` (as the upstream bridge does), then `SendMessage` with the conversation's
  `DefaultOutgoingID` and SIM payload. `ForceRCS` only for RCS chats in auto mode.
- After pairing, libgm reconnects itself after about 2 s; `pair` waits 6 s before saving. Do not shorten it.
- Your own participant id is not fixed; `peopleFromConversation` builds id to name from `GetConversation`.
- **Account ("Gaia") pairing** gets attachment download ids; QR-paired sessions only ever got tiny placeholder stubs. QR pairing
  is removed from gmsg (Google is removing it too).
- Full-size pictures: the page calls `/api/fullsize` once for a stub; the phone answers with a message update carrying the id.
- History is read newest-first in pages of 50 with a cursor; `Messages(conv, n)` caps at 1000 and reports `more`.
- Messages with `TOMBSTONE_*` status are phone notices ("RCS chat with X", someone joined) and render as centred notices.
- Reactions to attachments arrive as text (`<hair-space><ZWSP>❤️<ZWSP> to a photo<hair-space>`, iOS: `Reacted 😂 to an image`);
  `cleanTap` strips the invisible characters and the reaction folds onto the nearest earlier message with that kind of media.
- GIFs: GIPHY's API (Tenor's public API is closed). The key comes from `GMSG_GIPHY_KEY` or the Keychain account `giphy-key`.

## Web security model

- Listens on a loopback address only; any other `Host` header is refused (DNS rebinding).
- A random per-run token is required (header `X-Gmsg-Token`) on every `/api` route; it is shown once in the URL fragment.
- POSTs also need a same-origin `Origin` and the expected content type (JSON, or multipart for `/api/send-media`).
- All `/api` responses are `Cache-Control: no-store`: private data must never reach the browser's disk cache.
- CSP: `default-src 'none'`; scripts and styles from `'self'` only; `img-src`/`media-src` `'self' blob:`. The page only
  creates text nodes and sets attributes through the DOM API (no `innerHTML`).
- Outbound fetches (link previews, GIF pictures) resolve a name once, accept only public addresses on ports 80/443, dial the
  checked IP, do not follow redirects blindly, cap sizes, and never send cookies. GIPHY traffic is limited to `giphy.com` hosts.
- Uploads: extension allowlist, sniffed bytes (or a file signature for types Go cannot sniff) must match, size and count caps,
  held in memory. Rate limits on sends, reactions, uploads (attempts and accepted) and history loads.

## Credentials design

- Cookies: Keychain items written through `security -i` stdin in 2 KB base64 pieces, versioned, with a checksummed pointer
  flipped last, so a crash leaves either the old or the new set. `GMSG_KEYCHAIN_SERVICE` must match `[A-Za-z0-9._-]{1,200}`.
- Only `keepAlive` (under the rotation lock) and `pair`/`login` write cookies. `saveSession` updates `session.json` without
  cookies and never creates it. Keepalive adopts a strictly newer stored generation, stops when the session file is gone, and
  remembers a revoked login (`<service>.revoked`) so a scheduler does not keep hitting Google. A single 401/403 is rechecked
  against the Keychain before it counts as revoked. State files live in `<cache dir>/gmsg/` (`GMSG_STATE_DIR` overrides).
- Chrome sign-in is two-phase because `--remote-debugging-port=0` sets `navigator.webdriver` and Google then refuses the
  sign-in: (1) plain Chrome, the user signs in and presses Enter; (2) Chrome is stopped (flushing cookies) and restarted on the
  same temporary profile with an explicit debug port, `waitDebugPort` checks with `lsof` that our Chrome pid owns it, then we attach.
- Accepted, not fixed: Keychain items are created by `/usr/bin/security`, so any process running as the same user can read
  them; the debug port is reachable by local processes while the sign-in window is open; all google.com cookies are kept
  (renewal needs the session family); `unpair` does not sign the Google session out; `blobs` object URLs in the page are not
  revoked; ordinary texts like "+1 to a picture" can be mistaken for reactions.

## Front end notes

- Per-conversation message cache (max 30) paints a thread at once and refetches quietly; SSE events update cached threads;
  a text reaction drops that entry because the server folds it.
- Scrolling: only the first paint of a thread and your own send move the view; scrolled up you get a "N new" button.
- Single in-flight send with a snapshot of conversation, text and staged files; partial attachment failures use the server's
  `sent` count so nothing is resent.
- Start chat mirrors Google's New conversation: contacts (`/api/contacts`), chips, group mode. Numbers match on their full
  international form; the last ten digits are compared only when one side has no `+`.
- Theme: `data-theme` on `<html>`, saved in `localStorage` (`gmsg.theme`), applied before paint by `theme.js`.

## Review history

Two rounds of adversarial review (December 2026) are folded into the code and tests; regression tests carry the finding they
guard (`credentials_review_test.go`, `review2_server_test.go`, `web_browser_test.go`, `reactions_test.go`).
