# AGENTS.md

Notes for anyone (people or coding agents) continuing development of imquisitor-line. The
[README](README.md) describes it for users; this file describes how to work on it.

## What it is

LINE has no web client. imquisitor-line is a small Go program that logs in to LINE the way
LINE's Chrome extension does, keeps the connection, and serves a web UI on `127.0.0.1` that
[IMquisitor](https://github.com/ondrik/imquisitor) shows as a Custom service (and starts via
"Run with IMquisitor"). It works in any browser too.

- **Unofficial.** Not affiliated with LINE / LY Corporation; using it may violate LINE's terms of
  service. Keep the warning in the README, and don't add features that would make it look like
  an official client or that act on behalf of other people's accounts.
- The LINE protocol, encryption (Letter Sealing) and the white-box crypto come from the Go module
  [beeper/line](https://github.com/beeper/line) (MIT): we use its `pkg/line` (client, RPCs, SSE
  stream), `pkg/e2ee` and `pkg/ltsm` (code transpiled from LINE's extension). We **don't** use its
  `pkg/connector` (the Matrix bridge), but much of `internal/app` follows its logic; comments say
  which connector function a piece mirrors. When something is unclear, read the connector in the
  module cache (`go env GOMODCACHE`/github.com/beeper/line@…/pkg/connector) first.

Related repositories: [ondrik/homebrew-line](https://github.com/ondrik/homebrew-line) (the
Homebrew formula, built from source) and [ondrik/imquisitor](https://github.com/ondrik/imquisitor).

## Build, test, run

```sh
go vet ./... && go test ./...
go build -o imquisitor-line .
./imquisitor-line -debug          # serves on 127.0.0.1:29320 and prints the URL with the key
./imquisitor-line url             # prints the URL again
```

Pure Go, no cgo (`CGO_ENABLED=0`); it builds on Linux too, so the web UI and most logic can be
developed without a Mac. CI (`.github/workflows/ci.yml`) runs vet, tests (also with `-race`), the
UI end-to-end tests, and builds for darwin/arm64, darwin/amd64 and linux/amd64. Keep `gofmt` clean.

Real LINE behaviour can only be checked with a real account: say so when a change hasn't been
tried against LINE. For UI work, a mock server that serves `internal/web/ui/index.html` (with
`{{NONCE}}` replaced) and fake `/api/...` JSON is enough to check layout in a headless browser.

### Regression tests and known bugs

```sh
CGO_ENABLED=1 go test -race ./...            # CI runs this too
IMQL_KNOWN_BUGS=1 go test ./...              # also run the tests of open bugs (they fail)
node internal/web/ui/e2e/run.mjs [scenario]  # UI end-to-end tests (Node 22+, Python 3, Chrome)
```

- `internal/app/regression_test.go` and `internal/web/regression_test.go` hold regression tests
  for bugs found in review; the fakes (`fakeLINE`, `installFakeLINE`, `newLoggedInApp`, …) are in
  `internal/app/helpers_test.go`. A test whose bug is still open starts with `knownBug(t, N)`
  (issue #N): it is skipped unless `IMQL_KNOWN_BUGS=1`. **When you fix bug #N, delete its
  `knownBug` line(s)** so the test guards the fix. The CI job `known-bugs` runs them with
  `IMQL_KNOWN_BUGS=1` for information only (never red).
- `raceEnabled` (`race_test.go` / `norace_test.go`) is true under `-race`, for a bug that
  shows only there (`if raceEnabled { knownBug(t, N) }`).
- `internal/web/ui/e2e/`: `mock.py` serves the real `index.html` (nonce and CSP as in
  `server.go`) with fake `/api/...` data and control endpoints (`/ctl/...`); `cdp.mjs` drives
  headless Chrome (`$CHROME` or `google-chrome`); `scenarios.mjs` has the scenarios, which assert
  the correct behaviour; `run.mjs` runs them (all, or the ones named) and exits non-zero on a
  failure. Scenarios of open bugs are listed in `KNOWN_BUGS` in `run.mjs`: their failures are
  XFAIL; one that passes is XPASS (a warning: remove its entry). `--html FILE` serves another
  page, and `IMQL_KNOWN_BUGS=1` treats known bugs as failures, e.g. to check a fix.

## Releasing

There are no binaries; Homebrew builds from the tag.

1. CI green on `master`.
2. `git tag -a vX.Y.Z -m "…" && git push origin vX.Y.Z`.
3. In ondrik/homebrew-line, set `tag:` and `revision:` (the tagged commit) in
   `Formula/imquisitor-line.rb`, commit "imquisitor-line X.Y.Z", push. Its "Test formula" workflow
   builds and tests the formula on macOS (about 10 minutes); wait for it to pass.
4. Users run `brew upgrade ondrik/line/imquisitor-line`; a running helper notices the new binary
   within ~30 s and exits, and IMquisitor (or launchd) starts the new one.

## Layout

| Path | What it does |
|---|---|
| `main.go` | Commands (`serve`, `url`, `install-agent`, `uninstall-agent`), flags, startup; exits when the binary is replaced (upgrade) or, when started by IMquisitor (`IMQUISITOR_HELPER=1`), when IMquisitor is gone |
| `internal/store` | Data directory, `session.json` (tokens, certificate, exported E2EE keys, op revision, muted chats), the secret for the URL key. Mode 0700/0600 |
| `internal/agent` | Optional macOS LaunchAgent |
| `internal/suggestdump`, `debug.go` | `debug suggest-dictionary`: asks LINE's ShopService for sticker suggestion dictionaries and saves the answers, to study their undocumented format. The Chrome gateway answers 404 for these, so it speaks Thrift Compact (`compact.go`, schema-less decoder) to the legy servers at `/TSHOP4`, after a `getProfile` login check at `/S4`. Not used by the server |
| `internal/web/server.go` | HTTP server: security checks, JSON API, server-sent events (`/api/events`) |
| `internal/web/ui/index.html` | The whole web UI: one file, plain JS, no build step, no external resources |
| `internal/app/app.go`, `types.go` | `App` state (chats, contacts, caches), the types the UI sees (`Chat`, `Message`, `Event`) |
| `internal/app/login.go` | QR (+PIN) and email login, E2EE key export at login |
| `internal/app/client.go` | `call`/`callResult`: every LINE request goes through these (token refresh and retry, logged-out handling); `sanitizeError` |
| `internal/app/sync.go` | Session loop: SSE operation stream, revisions, reconnects, `handleOperation` (the op-code switch), `ingest` of new messages |
| `internal/app/chats.go` | Chat list (message boxes, groups, invitations), contacts, message fetching and conversion (`convertMessage`) |
| `internal/app/convert.go` | Content types, op codes, message text/placeholder rules |
| `internal/app/crypto.go` | Decryption; peer and group keys; creating group keys |
| `internal/app/send.go`, `sendfile.go` | Sending text (E2EE or plain), replies, mentions; pictures and files (E2EE/plain media flows, ZIP fallback) |
| `internal/app/media.go` | Media references, download/decrypt, in-memory cache (200 MB) |
| `internal/app/mentions.go`, `reactions.go`, `stickers.go`, `emoji.go`, `rich.go` | Mentions; reactions (incl. LINE emoji table from the connector); sticker packs and sending; owned LINE emoji packs and LINE emoji in sent text (REPLACE/STICON_OWNERSHIP); inline emoji, locations, contacts, posts |
| `internal/app/stickersuggest.go` | Experimental sticker suggestions for a typed word (`/api/stickers/suggest`): only per-sticker keywords from packs' productInfo.meta, as LINE's suggestion dictionaries are undocumented; the comment at the top has the findings |
| `internal/app/chatstate.go` | Muting, group invitations, read receipts |
| `internal/app/actions.go` | Unsend, friends, find by LINE ID, open chat, forward, link previews |
| `internal/app/unread.go` | Unread counts and the page title |

## How things work

- **Updates arrive as operations** on an SSE stream (`pollLoop` → `handleOperation`). Op codes
  are constants in `convert.go`, `reactions.go` and `chatstate.go`, with the connector's names
  (`consts.go` there). Messages arrive as `opSendMessage`/`opReceiveMessage` (25/26), media as
  `opSendContent` (43); our own sends are recognised by their `reqSeq` (`nextReqSeq(true)` /
  `consumeReqSeq`) so they aren't shown twice.
- **The UI** gets the state over JSON (`/api/state`, `/api/chats`, `/api/chats/{id}/messages`, …)
  and change notices over SSE (`Event`: `message`, `chats`, `unread`, `reaction`, `read`, …).
  Unread count goes to the page title `(N) LINE`, which IMquisitor shows as a badge; notifications
  are `new Notification(...)` in the page, which IMquisitor turns into macOS notifications.
- **Encryption**: `prepareOutgoing` decides per chat whether to encrypt (account, peer or group
  may have Letter Sealing off) and fetches/creates keys; `deliver` retries once after key
  rotation or an unregistered group key. Stickers are sent as plain metadata, as LINE does.
- **Media** is referenced by message ID (`mediaRef`), downloaded and decrypted on first request
  to `/api/media/{id}` and cached; SIDs `emi`/`emv`/`ema`/`emf` for E2EE images, videos, audio,
  files, `m` for plain ones.
- **Security of the local server** (see the comment at the top of `server.go`): loopback only,
  `Host` check against DNS rebinding, a secret cookie set from the `?key=` URL, `Origin` check on
  every state-changing request, a strict CSP with a per-response nonce. The page must build DOM
  with `textContent`/`createElement`, never `innerHTML` with message data. Images from the network
  are proxied through the helper and only from LINE's CDN hosts (see `lineImageURL`), so a
  message can't make the helper fetch arbitrary addresses.
- **Never log** tokens, keys or message contents; use `sanitizeError` for errors that may quote
  LINE responses.

## Adding a feature

1. Find how the connector does it (`pkg/connector`, `pkg/connector/handlers`) and which
   `pkg/line` client method it uses; mirror its edge cases.
2. Add the logic to `internal/app` with a test (tests build an `App` from a temp `store`; see
   `newReactionTestApp` in `reactions_test.go` and `next` for reading events).
3. Add the endpoint to the `Backend` interface and the routes in `server.go`, and to
   `fakeBackend` in `server_test.go`.
4. Add the UI in `index.html`; check `node --check` on its script and look at it in a browser.
5. Update the "What works" / "Not supported" lists in the README.
