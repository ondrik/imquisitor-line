# imquisitor-line

A small local helper that lets you use **LINE** inside
[IMquisitor](https://github.com/ondrik/imquisitor). LINE has no web client,
so this program talks to LINE itself and serves a web UI on `127.0.0.1` that
you add to IMquisitor as a *Custom* service.

> **Unofficial — use at your own risk.** This is not affiliated with or
> endorsed by LINE / LY Corporation. It logs in the way LINE's **Chrome
> extension** does (using [beeper/line](https://github.com/beeper/line)), so it
> takes LINE's single extension/PC slot: logging in here logs out a LINE Chrome
> or PC session, and vice versa. **Using unofficial clients may violate LINE's
> terms of service and could get your account restricted.** Use it only with
> your own account.

## Install (macOS)

With [Homebrew](https://brew.sh). The formula builds the helper from source
on your Mac (it needs Go, which Homebrew installs for the build):

```sh
brew install ondrik/line/imquisitor-line
imquisitor-line url     # prints the URL for IMquisitor
```

Then [add it to IMquisitor](#add-to-imquisitor). IMquisitor runs the helper
while IMquisitor itself runs; nothing starts at login. After `brew upgrade`,
the helper notices the new version within about 30 seconds, exits, and
IMquisitor starts the new one.

To remove it, delete the service in IMquisitor, then:

```sh
brew uninstall imquisitor-line
```

Your login and keys stay in the [data directory](#data-and-security); delete
it too if you don't want them kept.

## What works

- Login with a QR code (shown in the page; then a PIN on your phone), or
  with email and password. LINE's end-to-end encryption ("Letter Sealing")
  keychain is exported at login, like the Chrome extension does.
- Chat list (1:1 chats, groups, rooms) with names, pictures, previews and
  unread counts.
- Messages of a chat, decrypted (the last 50; scroll up or click "Load earlier
  messages" for older ones, 50 at a time); live updates; sending text (end-to-end
  encrypted when the chat uses Letter Sealing); marking a chat read when you
  open it.
- Pictures, videos and stickers are shown inline (pictures and videos have a
  Save button that puts them in ~/Downloads via IMquisitor; downloaded from LINE and decrypted by
  the helper on demand, cached in memory up to 200 MB; click a picture to
  enlarge it). Files show as a card with a type badge, name, size and until
  when LINE keeps them; clicking it downloads and decrypts the file and saves it
  to ~/Downloads (with "Downloading…" and any error shown on the card). The
  helper serves only pictures, videos and audio for showing in the page; any
  other file (HTML, SVG, …) is only ever a download, so it can't run in the
  helper's page. Other
  non-text messages are shown as placeholders such as `[Voice message]`. Messages that can't be decrypted show
  `[Could not decrypt]`.
- Sending pictures and files: drag them onto the open chat, paste a picture
  (or copied files) into the message box, or click the paperclip. Each file is
  sent as its own message (up to 50 MB; a "Sending name…" line shows the
  progress and any error). JPEG, PNG and GIF pictures (up to 20 MB and
  100 megapixels) are sent as LINE pictures with a preview; WebP pictures are
  converted to JPEG (or PNG when transparent) first. Everything else, including
  videos and bigger pictures, is sent as a LINE file. Media is end-to-end
  encrypted when the chat uses Letter Sealing and LINE asks for encrypted media
  uploads, and uploaded plain otherwise (as beeper/line does). If LINE refuses
  a file type from the Chrome-extension client, the file is sent again inside a
  `.zip`. Sent pictures and files show up right away.
- The page title is `(N) LINE` with N unread messages (IMquisitor shows it as
  a badge), and new messages trigger `new Notification(...)`, which IMquisitor
  turns into macOS notifications. No notification is shown for the chat you
  are looking at.
- Phone notifications stay on (the Chrome extension turns them off by
  default; this helper turns them back on at every connect, like beeper/line).

- Replies: hover a message and click ↩; replies show a quote of the original.
- Mentions: type `@` in a group to pick a member (or All); mentions of you
  are highlighted, notified as "… mentioned you" and marked with `@` in the
  chat list.
- Reactions: reactions show under each message (hover a chip to see who
  reacted). Hover a message and click ☺ to react with one of LINE's six
  reactions or a LINE emoji; click your own reaction to remove it. Reactions
  to your messages are notified.
- Stickers: the sticker button next to the paperclip opens your sticker packs
  (the ones your LINE account owns, with a "recently used" tab); click a
  sticker to send it, also as a reply. LINE itself doesn't allow stickers as
  reactions.
- Muting: the bell in the chat header mutes a chat's notifications here
  (mentions of you still notify). Groups muted in the LINE apps are muted
  here too, and show 🔕 in the chat list and "Muted in LINE" in the header;
  the helper can't change that setting, so unmute them in LINE on your phone.
- "Read" marks: your messages show "Read" (or "Read N" in groups) once
  people read them. Only reads that happen while the helper runs are known.
- Message menu (⋯ on hover): reply, forward to another chat, copy the text,
  and unsend your own messages (LINE allows it for 24 hours).
- Voice messages play in the chat; locations show as a card with an "Open in
  Maps" link; shared contacts and group notes/albums show as cards.
- Emoji: the ☺ button next to the sticker button opens an emoji picker with
  ordinary emoji (a few categories and a "recently used" tab) and the LINE
  emoji packs your account owns. An ordinary emoji is inserted as text; a
  LINE emoji is inserted as its text, e.g. `(smile)`, and sent as a LINE
  emoji inside the text message (if you edit that text before sending, it
  goes as plain text). LINE emoji inside received text messages are shown as
  pictures.
- Emoji suggestions while typing: after a word of two or more letters (e.g.
  "love", "thanks", "díky"), a strip above the composer offers matching
  emoji, ordinary ones by keyword first, then your LINE emoji whose text
  matches. Click one, or press Tab (the first or the highlighted one), or ↑/↓
  and Enter; Escape hides the strip, and Enter still sends when nothing is
  highlighted. The emoji is added after the word, which stays (as in the
  LINE app). Turn suggestions off with the checkbox at the bottom of the
  emoji picker.
- Sticker suggestions (**experimental**, usually empty): the LINE apps
  suggest stickers from keyword dictionaries LINE doesn't document, so the
  helper only uses keywords that a sticker pack's metadata gives per sticker.
  The packs checked so far have none, so in practice no stickers are
  suggested. When there are some, they show after the emoji in the same
  strip; clicking one sends it and removes the typed word.
  To help work out LINE's dictionary format, `imquisitor-line debug
  suggest-dictionary` asks LINE for the dictionaries (read-only) and saves the
  answers and files in `suggest-dump/` in the data directory; the login token
  and your profile are not saved. LINE's gateway for the Chrome extension
  doesn't offer these requests, so the command sends them to LINE's main
  servers, as the open-source client CHRLINE does, after checking that they
  accept the helper's login.
- Links get a preview (title, description and picture) from LINE's page
  info service, as in the LINE apps.
- Group invitations show in the chat list with Join and Decline.
- New chats: the + next to the search box lists your friends and finds
  people by their LINE ID.
- Groups that nobody has sent an encrypted message to yet get a new
  encryption key automatically (as the LINE apps do).

Not supported: sending voice messages, sending videos as LINE videos (they
go as files), replying with pictures or files, creating groups. Forwarded pictures and videos are sent as files.

## Build

Requires Go 1.27 or newer (pure Go, no cgo).

```sh
go build -o imquisitor-line .
# cross-compile for macOS:
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o imquisitor-line-darwin-arm64 .
CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -o imquisitor-line-darwin-amd64 .
```

CI (GitHub Actions) runs `go vet`, `go test` and checks that it builds for
macOS and Linux. No binaries are published: build it yourself or use the
Homebrew formula.

For development notes (code layout, how the parts work, releasing), see
[AGENTS.md](AGENTS.md).

## Run it without IMquisitor's help

```sh
./imquisitor-line            # serve in this terminal (prints the URL to use)
./imquisitor-line url        # print the URL again
```

Flags: `-addr 127.0.0.1:29320` (loopback only), `-data DIR`, `-debug`.

If a copy is already serving on the port, IMquisitor uses it and doesn't start
another one. To run it at login instead (macOS), `imquisitor-line
install-agent` installs a LaunchAgent
(`~/Library/LaunchAgents/io.github.ondrik.imquisitor-line.plist`, `RunAtLoad`,
`KeepAlive`, log in `imquisitor-line.log` in the data directory), and
`imquisitor-line uninstall-agent` removes it. For a Homebrew install the agent
uses the version-independent `$(brew --prefix)/opt/imquisitor-line/bin` path.

## Add to IMquisitor

1. In IMquisitor, add a **Custom** service:
   - **URL**: the output of `imquisitor-line url`, e.g.
     `http://127.0.0.1:29320/?key=…`;
   - **Run with IMquisitor**: `imquisitor-line`.

   IMquisitor needs version 0.2.6 or newer for "Run with IMquisitor". Its log
   is in `~/Library/Application Support/IMquisitor/helpers/`.
2. Log in with the QR code: in the LINE app on your phone, open the QR code
   reader (e.g. *Home → Add friends → QR code*), scan the code and enter the
   PIN shown on the page.

The `key` in the URL is a random secret created on first run; the page trades
it for a cookie. Anyone who has it can read and send your LINE messages, so
don't share it. To change it, quit IMquisitor, delete the `secret` file in the data
directory, and update the URL in IMquisitor with the new `imquisitor-line url`.

## Data and security

- Data directory: `~/Library/Application Support/IMquisitor-LINE` on macOS,
  `$XDG_DATA_HOME/imquisitor-line` (default `~/.local/share/imquisitor-line`)
  elsewhere. Directory mode 0700, files 0600.
- `session.json` holds the LINE access and refresh tokens, the login
  certificate (lets a later login skip the PIN) and your exported end-to-end
  encryption private keys. **It is not stored in the macOS Keychain** in this
  version; protect it like a password. Your LINE password is never stored.
- The server only listens on 127.0.0.1, rejects requests whose `Host` isn't
  `127.0.0.1:<port>` or `localhost:<port>` (DNS rebinding), requires the
  secret cookie (HttpOnly, SameSite=Strict) on every page and API call, and
  checks `Origin` on every state-changing request. The page has a strict
  Content Security Policy and renders messages as text.
- Tokens and message contents are not logged.
- When LINE ends the session (for example after a login elsewhere), log in
  again in the page. There is no automatic re-login with a password.

## Credits

The LINE protocol, login and encryption code come from
[beeper/line](https://github.com/beeper/line) (MIT, Tulir Asokan), used as a Go
module; this helper's session logic mirrors its `pkg/connector`. See
[NOTICE](NOTICE).

License: MIT, see [LICENSE](LICENSE).
