# gmsg

A small, local, **unofficial** web client and command-line tool for Google Messages (SMS, MMS and RCS), built on
[`libgm`](https://github.com/mautrix/gmessages) from the mautrix project.

`gmsg web` gives you your phone's conversations in a browser tab on your Mac that looks and behaves much like Google's
own Messages for web, plus a few things the official client does not do well: text-style reactions from iPhones are
folded onto the message they belong to, pictures arrive at full size, history loads on demand, and everything runs on
your machine, talking only to Google's messaging servers and (when you ask) to GIPHY.

> **gmsg is not affiliated with, endorsed by or supported by Google.** It speaks the same undocumented protocol as
> Messages for web. Google can change or block that protocol at any time, and using it may be against Google's terms of
> service for your account. Read [Risks](#risks-and-limits) before you pair a real account.

## Contents

- [Features](#features)
- [How it works](#how-it-works)
- [Requirements](#requirements)
- [Install and first run](#install-and-first-run)
- [Using the web client](#using-the-web-client)
- [Command reference](#command-reference)
- [Keeping the login alive](#keeping-the-login-alive)
- [Security model](#security-model)
- [Risks and limits](#risks-and-limits)
- [Troubleshooting](#troubleshooting)
- [Development](#development)
- [License and credits](#license-and-credits)

## Features

**Reading**

- Conversation list with unread marks, group avatars (up to four members' photos stacked), contact photos, and
  "typing…" indicators.
- Threads in a layout modelled on Google's: grouped bubbles, sender names and photos in group chats, centred time
  stamps, delivery state under your latest message, dark mode.
- Inline pictures, GIFs, videos, audio and file chips; link previews (made by your phone, or fetched on request by a
  guarded fetcher: see [Security model](#security-model)).
- **Reactions that work.** Native RCS reactions are shown on their message with who reacted on hover. iPhone-style text
  reactions (`Loved “…”`, `Reacted 😂 to a movie`, `😂 to “…”`)
  are folded onto the right message instead of cluttering the thread. A reaction whose message no longer exists is
  shown as a small dashed message from its sender rather than lost.
- History on demand: a thread opens with the latest messages and loads older ones when you reach the top.
- Phone notices ("Chat with …", someone joined) as centred notices.

**Writing**

- Send text, react with any emoji, **attach pictures, videos and files** (paperclip, drag and drop, or paste), search
  **GIFs** (GIPHY) and pick **emoji**.
- **Start chat** works like Google's: top contacts, an A–Z contact list with photos, search with highlighted matches,
  matching group chats, and "Start group conversation" for several recipients.

**Command line**

- `gmsg list`, `gmsg send` (asks you to type `yes`), and `gmsg listen`, which prints one JSON line per incoming
  message and can POST the same JSON to a webhook (handy for alerting scripts).

**Housekeeping**

- Google login cookies live in the **macOS Keychain**, never in a file, and are renewed automatically
  (see [Keeping the login alive](#keeping-the-login-alive)).
- Options menu (the three dots) with a dark-mode switch; more settings can go there.

## How it works

```
  browser tab  ──HTTP, loopback only, token-protected──▶  gmsg web  ──libgm──▶  Google messaging servers  ──▶  your phone
  (static page: vanilla JS + CSS)                        (Go server)           (Google account session)       (Google Messages)
```

- Your **phone stays the transport**. Google Messages on the phone sends and receives the real SMS/MMS/RCS; `gmsg`
  is a paired "web client", exactly like opening messages.google.com on a computer.
- **Pairing is account pairing** (the way Google's current web client does it): you sign in to your Google account in
  a Chrome window, `gmsg` obtains the session cookies and an attestation token, and the phone asks you to confirm an
  emoji. QR-code pairing (Google is removing it) is not supported. Account pairing also matters for pictures: with the
  older QR sessions the phone only delivered tiny placeholders for most MMS/RCS attachments.
- The Go server serves a single embedded page and a JSON/SSE API, and keeps no database. The only state on disk is a
  small `session.json` (pairing keys, no cookies) and lock/timestamp files; cookies are in the Keychain.

## Requirements

- **macOS.** Cookie storage uses the system Keychain (`/usr/bin/security`) and the sign-in uses the Chrome you have
  installed. Other systems would need a different cookie store and browser launcher.
- **Google Chrome** (for the one-time sign-in; it is not needed afterwards).
- **Go 1.26 or newer** to build.
- An Android phone with **Google Messages** that is signed in to the same Google account, online, with the
  "Messages for web" / device pairing feature available. Keep the phone unlocked and Messages open while pairing.
- Optional: a free [GIPHY API key](https://developers.giphy.com/) for GIF search.

## Install and first run

```sh
git clone https://github.com/jribnik/gmsg.git && cd gmsg
go build -o ~/go/bin/gmsg .          # or: go install .
```

1. **Pair.**

   ```sh
   gmsg pair
   ```

   A Chrome window opens on a throw-away profile. Sign in to the Google account your phone's Messages uses. When the
   window shows a page of plain text starting with `[[`, return to the terminal and press **Enter**. `gmsg` then
   reopens that profile briefly to read the session, starts the pairing, and prints an **emoji**; tap the same emoji
   on your phone. The temporary Chrome profile is deleted afterwards; the cookies go to the Keychain.

2. **Run the web client.**

   ```sh
   gmsg web
   ```

   It prints a URL like `http://127.0.0.1:8765/#<token>`. Open it. The token is valid for this run only and is
   removed from the address bar as soon as the page loads. Restart `gmsg web` after upgrading the binary.

3. **Optional: GIF search.** Create a free key at <https://developers.giphy.com/> (choose the **API**, not the SDK),
   then:

   ```sh
   gmsg set-giphy-key      # paste the key; it is stored in the Keychain, never on the command line
   ```

4. **Optional but recommended: keep the login alive** with the `launchd` job described [below](#keeping-the-login-alive).

## Using the web client

- **Start chat** (top left): pick a contact (opens the existing chat if there is one), type a name or a number, or use
  "Start group conversation". Several recipients become a group.
- **Message box**: Enter sends, Shift+Enter inserts a line. The icons inside the box open the emoji picker, GIF search
  and file picker. You can also drop files on the thread or paste an image. Picked files and GIFs wait in a tray above
  the box until you press send; the first one carries your text as its caption.
- **React**: hover a message and use the smiley button, or click a reaction chip to toggle your own.
- **Options** (three dots, top right of a thread): currently the dark-mode switch.
- **Links**: previews made by your phone appear on their own. For other links there is a "Preview link" button; it
  fetches the page through a guarded fetcher on the server. `gmsg web --auto-previews` fetches them automatically
  (which tells every linked site your IP address).

## Command reference

| Command | What it does |
|---|---|
| `gmsg pair` | Sign in with Chrome and pair this Mac with your phone. Refuses to run if a session exists. |
| `gmsg login` | Renew the Google cookies (for example after `401` errors) without re-pairing. |
| `gmsg web [--addr host:port] [--auto-previews]` | The web client. Default `127.0.0.1:8765`; the address must be loopback. |
| `gmsg list [n]` | Recent conversations. |
| `gmsg send <+number> <text>` | Send one message after you type `yes`. There is deliberately no `--yes`. |
| `gmsg listen [--webhook URL] [--include-old] [--outgoing]` | One JSON line per incoming message on stdout; optional webhook POST (retries 5xx/429/network errors). Never sends anything. |
| `gmsg keepalive` | One cookie renewal, for a scheduler. Exits non-zero if Google rejected the cookies. |
| `gmsg set-giphy-key` | Store a GIPHY API key (read from stdin) in the Keychain. |
| `gmsg unpair` | Remove the pairing and the stored cookies from this Mac. It does **not** sign the Google session out. |

`gmsg listen` records contain `id`, `conversation_id`, `sender`, `sender_name`, `text`, `timestamp` (RFC 3339 UTC),
`timestamp_ms`, `direction`, and `old` (only when true).

**Environment variables**

| Variable | Purpose |
|---|---|
| `GMSG_SESSION` | Path of `session.json` (default `~/Library/Application Support/gmsg/session.json`). |
| `GMSG_KEYCHAIN_SERVICE` | Keychain service name (default `gmsg`). |
| `GMSG_STATE_DIR` | Where lock/timestamp files live (default `~/Library/Caches/gmsg`). |
| `GMSG_CHROME` | Path of the Chrome executable to use for sign-in. |
| `GMSG_GIPHY_KEY` | GIPHY key (overrides the Keychain item). |

## Keeping the login alive

The session depends on Google login cookies. Google's own pages renew the short-lived one every ten minutes; if
nothing does, the session is rejected after some hours (you will see `401 … SESSION_COOKIE_INVALID`). `gmsg` renews
it itself while `list`, `send`, `listen` or `web` run, and `gmsg keepalive` does a single renewal for a scheduler.

A ready-made macOS agent is in [`launchd/`](launchd/gmsg-keepalive.plist.example): copy it to `~/Library/LaunchAgents/`, replace `YOU` in the paths, and load
it with `launchctl bootstrap gui/$(id -u) <plist>`. It runs `gmsg keepalive` at load and every ten minutes. All renewals
share a file lock and a minimum gap, and each stored cookie set is versioned, so several processes can run together
without forking the session. If Google ever rejects the cookies, renewals stop until you run `gmsg login`.

## Security model

`gmsg web` can read and send your messages, so it is built defensively:

- **Loopback only**, with a Host allowlist (blocks DNS rebinding) and a random **per-run token** that must accompany
  every API call as a header (a web page you visit cannot make cross-origin calls carrying a custom header).
  Writes additionally require a same-origin `Origin` and the expected content type.
- **Strict CSP** (no inline script or style), `nosniff`, no referrer, same-origin resource policy. The page only ever
  creates text nodes from server data.
- **Media** is served only if the bytes sniff as a real image/audio/video type; anything else is forced to download.
- **Outbound fetches** (link previews, GIF pictures) go through a dialer that resolves a name once and connects only to
  a checked **public** address, over http/https on ports 80/443, with size caps and redirect re-checks; GIPHY traffic is
  restricted to `giphy.com` hosts and the API key never appears in responses, errors or logs.
- **Uploads** are checked server-side: an extension allowlist, the content must match the claimed type, size and count
  limits, held in memory only.
- **Rate limits** on sends, reactions, uploads and history loads. Message text is never logged.
- **Cookies** are stored only in the Keychain, via `security -i` (so they never appear in a process list), in
  checksummed, versioned pieces that are written atomically.

What this does **not** protect against: any program running as your user can read the cookies from the Keychain
(`/usr/bin/security` creates the items and is trusted by them) and can reach the loopback server if it learns the
token. While the one-time sign-in window is open, Chrome's debugging port is reachable by local processes. Treat the
Mac account as the trust boundary.

## Risks and limits

- **Terms of service and account risk.** Messages for web is a Google product; clients like this are unofficial.
  Signing in from automation-like software can trigger Google's abuse checks ("Couldn't sign you in", forced
  re-authentication, sessions revoked). Use an account you can afford to have challenged, and do not run this against
  accounts you do not own.
- **Protocol drift.** `libgm` is reverse-engineered. If pairing or sending suddenly breaks, update the `libgm`
  dependency first.
- **No RCS-only management features.** No group admin, mute/archive, calls, stickers, voice recording or scheduled send.
  Text-style (iPhone) reactions cannot be removed from here.
- **History is whatever the phone has.** A reaction to a message the phone no longer has (deleted by the sender, say)
  has nothing to attach to.
- **macOS only** as shipped (Keychain, Chrome launch, `launchd`).
- **Non-US numbers need a `+`.** A bare 10-digit number is read as a US/Canada number; type `+<country code>…` for anything else.
- **One session at a time** per pairing is the safe way to run; see the keepalive notes.

## Troubleshooting

| Symptom | What to do |
|---|---|
| `401 … SESSION_COOKIE_INVALID` / "run `gmsg login`" | The cookies were rejected. Run `gmsg login`, then restart `gmsg web`. Set up the keepalive agent so it does not recur. |
| "Couldn't sign you in" or "This browser or app may not be secure" in the Chrome window | Google judged the browser automated or the sign-in risky. Use the current build (it starts Chrome with no debugging flags during sign-in), check `myaccount.google.com/notifications`, sign in once in your normal browser, or wait a few hours. |
| Pictures look blurry / "Preview only" | You are on an old QR session. Re-pair with `gmsg pair` (account pairing). |
| GIF button says it needs a key | `gmsg set-giphy-key`, then restart `gmsg web`. |
| Contact list is empty | The phone must be online; contacts are read from it on first use and cached for ten minutes. |
| Nothing connects | Is Messages open on the phone, and is the phone online? `gmsg list` shows whether the session works at all. |

## Development

```sh
go vet ./... && go test -race ./...
GMSG_CHROME_TEST=1 go test -run 'TestBrowser|PlainLaunch|TwoPhase|DebugPort' ./...   # real headless Chrome
go build -tags debug -o gmsg-debug .      # adds developer-only commands (message dumps); never ships in a normal build
```

- The server is `web.go` plus focused files (`web_upload.go`, `web_gif.go`, `web_media.go`, `web_preview.go`,
  `web_contacts.go`); the page is `web/app.js` + `web/app.css` + `web/index.html`, embedded with `go:embed`.
- Cookie handling is `cookiestore.go` (Keychain v2 format), `cookierotate.go` (renewal), `cookielock.go`
  (cross-process lock and state), `googlepair.go` (sign-in and pairing).
- Tests use a fake phone (`fakeBE` in `web_test.go`); nothing in the default test run touches a real phone or Google.
  The Keychain tests use throw-away service names and skip when the Keychain is unreachable.
- Design notes, protocol facts and the credential design are in [`CLAUDE.md`](CLAUDE.md) (written for coding agents, readable by people).

Pull requests are welcome; please keep the security model above intact (token on every route, no inline script, text
nodes only) and add a test for anything that sends, stores credentials, or fetches a URL.

## License and credits

The icon in `web/` and `docs/icon/` is original to this project. gmsg is licensed under the **GNU Affero General Public License v3.0** (see [`LICENSE`](LICENSE)), because it builds on
`libgm` from [mautrix-gmessages](https://github.com/mautrix/gmessages) (AGPL-3.0). Thanks to Tulir Asokan and the
mautrix contributors for reverse-engineering the protocol.

"Google", "Google Messages", "Android" and "RCS" are trademarks of their respective owners; "GIPHY" is a trademark
of GIPHY. This project is not affiliated with any of them. GIF search is "Powered by GIPHY".
