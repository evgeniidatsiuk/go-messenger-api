# go-messenger-api

An "open messaging" HTTP gateway for personal messenger accounts (Telegram
and WhatsApp), also used as a vehicle for learning production-grade Go.

Run it: `go run .` → `http://localhost:8080/api/docs`

API docs: `http://localhost:8080/api/docs` (Swagger UI; spec at
[`internal/docs/openapi.yaml`](internal/docs/openapi.yaml), served at
`/api/docs/openapi.yaml`). A test fails if a route is added without being
documented.

## Accounts (several numbers)

One server runs several messenger accounts: for example the Telegram and
WhatsApp numbers of each store in the CRM. List them in a JSON file
(see [`accounts.example.json`](accounts.example.json)) and point
`ACCOUNTS_FILE` at it:

```sh
cp accounts.example.json accounts.json && chmod 600 accounts.json   # edit the tokens
export ACCOUNTS_FILE=accounts.json TELEGRAM_APP_ID=… TELEGRAM_APP_HASH=… ADMIN_TOKEN=$(openssl rand -hex 32)
go run .
```

Each account has its own session (`data/<id>.session.json` or
`data/<id>.whatsapp.db`), webhooks and **API token, and the token picks the
account**: the bearer token on `/telegram` and `/whatsapp` routes, the `Api` /
`Api-Key` header on e-chat routes. That is how e-chat tells accounts apart
too, so the CRM keeps its per-store keys and every URL stays the same. Link
each account once at `/telegram/login?token=<its token>` or
`/whatsapp/login?token=<its token>`.

- Media links are opened without a token, so they carry the account:
  `/a/<id>/telegram/media/…`. Any route also works under `/a/<id>/`, still
  with its token.
- `GET /accounts` with `Authorization: Bearer $ADMIN_TOKEN` lists every
  account and its login state, for monitoring.
- The file must be readable by its owner only (`chmod 600`); `accounts.json`
  and `data/` are in `.gitignore`.
- `PUBLIC_URL`, `ADMIN_TOKEN`, `DATA_DIR`, `TELEGRAM_APP_ID` and
  `TELEGRAM_APP_HASH` can be in the file or in the environment.

Without `ACCOUNTS_FILE`, the variables below define one Telegram and one
WhatsApp account, as before, with their existing session files.

## Telegram

Exposes **your own Telegram account** (not a bot) over HTTP via MTProto
([gotd/td](https://github.com/gotd/td)). You log in once by scanning a QR code
with the Telegram app; the session is saved to disk and reused on restart.

### Setup

1. Create an app at <https://my.telegram.org> → *API development tools* to get an app ID and hash.
2. Run with:

   ```sh
   export TELEGRAM_APP_ID=123456
   export TELEGRAM_APP_HASH=your_app_hash
   export TELEGRAM_API_TOKEN=$(openssl rand -hex 32)
   go run .
   ```

3. Open `http://localhost:8080/telegram/login?token=$TELEGRAM_API_TOKEN` and scan
   the QR code (Telegram → Settings → Devices → Link Desktop Device). If the
   account has 2FA, the page asks for the password.

| Variable | Required | Default | Purpose |
|---|---|---|---|
| `TELEGRAM_APP_ID` | yes | – | App ID from my.telegram.org; Telegram is disabled without it |
| `TELEGRAM_APP_HASH` | yes | – | App hash from my.telegram.org |
| `TELEGRAM_API_TOKEN` | yes | – | Bearer token on every `/telegram` route, at least 16 characters; it also picks the account |
| `TELEGRAM_SESSION_PATH` | no | `telegram.session.json` | Where the auth key is stored |
| `TELEGRAM_PUBLIC_URL` | for media links | none | Public base URL of this server, e.g. `https://msg.example.com`; without it messages carry no `media.url` |
| `TELEGRAM_MEDIA_SECRET` | no | `TELEGRAM_API_TOKEN` | Key that signs media download links; changing it invalidates links already sent |
| `TELEGRAM_ECHAT_WEBHOOK_URL` | no | none | Subscribes this URL to all chats in e-chat format at startup |

> **Security:** the session file grants full access to the account. It is in
> `.gitignore`; never commit or share it. The API token is required: the
> server refuses to start without one.

### Endpoints

All routes take `Authorization: Bearer <token>` (or `?token=`).

| Method | Path | Description |
|---|---|---|
| `GET` | `/telegram/login` | Browser login page with the QR code |
| `GET` | `/telegram/login/status` | Login state: `connecting`, `logged_out`, `waiting_scan`, `password_needed`, `authorized`, `failed` |
| `POST` | `/telegram/login/qr` | Start a QR login |
| `GET` | `/telegram/login/qr.png` | Current QR code as PNG |
| `POST` | `/telegram/login/password` | Submit 2FA password: `{"password": "..."}` |
| `POST` | `/telegram/logout` | Log out and drop the session |
| `GET` | `/telegram/dialogs?limit=50` | Recent private chats (limit 1–100) |
| `GET` | `/telegram/dialogs/:peer/messages?limit=50&before_id=0` | Message history, newest first |
| `POST` | `/telegram/dialogs/:peer/messages` | Send `{"text": "...", "file_url": "https://...", "reply_to": 123}`: text up to 4096 chars, or a file with a caption up to 1024 |
| `PATCH` | `/telegram/dialogs/:peer/messages/:id` | Edit your message: `{"text": "..."}` |
| `DELETE` | `/telegram/dialogs/:peer/messages/:id?for_everyone=true` | Delete a message (only for you unless `for_everyone`) |
| `PUT` | `/telegram/dialogs/:peer/messages/:id/reaction` | React: `{"emoji": "👍"}` |
| `DELETE` | `/telegram/dialogs/:peer/messages/:id/reaction` | Remove your reaction |
| `POST` | `/telegram/webhooks` | Subscribe: `{"url": "https://...", "peer": "+380..."}`; returns the signing `secret` once |
| `GET` | `/telegram/webhooks` | List subscriptions with delivered / failed / dropped counters |
| `DELETE` | `/telegram/webhooks/:id` | Unsubscribe |
| `GET` | `/a/:account/telegram/media/:peer/:id?sig=...` | Download a message's file. No token: the link is signed (it is the `media.url` of a message) |

`:peer` is a numeric user ID (from `/dialogs`), a `@username` or a `+phone`
number. The Telegram service chat (777000) carries login codes, so it is never
listed, read, written to or forwarded. Media messages carry a `media` object
(`type`: photo, video, voice, sticker, document, …, plus file name, size,
duration, and `url` when `TELEGRAM_PUBLIC_URL` is set); the caption is in
`text`. The file is not stored: the signed `url` streams it from Telegram on
each request. A phone number resolves only if the person is in your contacts or
lets anyone find them by number, and Telegram rate-limits these lookups.

Sending a file: `file_url` must be an `http(s)` URL this server can download
(up to 50 MB). JPEG, PNG and WebP go as photos (Telegram recompresses them);
anything else goes as a document, named from `Content-Disposition` or the URL.
A URL that cannot be downloaded answers 422.

### Pacing (not getting the account banned)

A personal account is limited far harder than a bot: bursts get `FLOOD_WAIT`
("wait N seconds"), and messaging many people quickly gets `PEER_FLOOD`, a spam
restriction that can last days. Every Telegram call therefore goes through a
pacer (`internal/telegram/ratelimit.go`):

- sends, edits, deletes and reactions: a burst of 3, then 1 per second, and at
  most 1 per second to the same chat;
- `@username` / `+phone` lookups: a burst of 3, then 1 per 6 seconds (results
  are cached, so repeat sends to the same person do not look up again);
- other calls: 10 per second; file transfers are not paced.

Calls queue in arrival order. One that would wait more than 30 s is refused at
once with `429 Too Many Requests` (`Retry-After: 30`; e-chat routes answer
`Too many requests. try again later`), so a CRM retries later instead of piling
up requests. When Telegram still answers `FLOOD_WAIT`, that kind of call pauses
for everyone; waits up to a minute are waited out and retried, longer ones
answer 429 with Telegram's `Retry-After`.

```sh
curl -H "Authorization: Bearer $TELEGRAM_API_TOKEN" \
     -d '{"text":"hello"}' localhost:8080/telegram/dialogs/@durov/messages
```

### Webhooks

The API is a pure proxy ("open messaging"): it stores nothing besides the
session file. Subscriptions live in memory and are lost on restart, so
subscribers should re-register on startup.

Subscribe to one chat (`peer` as above) or to every private chat (`"*"` or
omitted). Events cover both sides and every device, including your phone and
this API:

| `type` | When | Payload |
|---|---|---|
| `message.new` | a message is sent or received | `message` |
| `message.edited` | its text or media changes | `message` with `edited_at` |
| `message.reaction` | a reaction is added, changed or removed | `reaction: {message_id, reactions}`, plus `message` when known |
| `message.deleted` | messages are deleted | `message_ids` |

Telegram reports deletions by ID only. The server traces them to their chat
through an in-memory cache of the last 10,000 messages it has seen (IDs only,
no content); untraceable deletions go to all-chats subscribers without `peer`.

A `message.new` event looks like:

```json
{
  "id": "6f1c…",
  "type": "message.new",
  "subscription_id": "b2e4…",
  "peer": {"id": 42, "first_name": "Ann", "phone": "380…"},
  "message": {"id": 1234, "from_id": 42, "outgoing": false, "text": "look", "date": "2026-12-07T10:00:00Z",
              "media": {"type": "photo"}}
}
```

with headers `X-Webhook-Id`, `X-Webhook-Timestamp` and
`X-Webhook-Signature: sha256=<hex HMAC-SHA256 of "timestamp.body" under the secret>`.
Verify the signature, reject old timestamps, and deduplicate on `id`.

Delivery: per-subscriber queue (256 events, then drops), order preserved,
10 s timeout, up to 3 retries (1 s, 2 s, 4 s) on network errors, 5xx, 408 and
429. Other 4xx answers and redirects are not retried. To reply, call
`POST /telegram/dialogs/:peer/messages`.

```sh
curl -H "Authorization: Bearer $TELEGRAM_API_TOKEN" \
     -d '{"url":"https://example.com/hook","peer":"+380501234567"}' \
     localhost:8080/telegram/webhooks
```

### e-chat compatibility

The Telegram part of the [e-chat](https://e-chat.tech) API is served under
`/echat/telegram/api`, so a client built for e-chat (easy_crm_backend) switches
by changing its base URL. No storage is added; see the limits below.

| e-chat | Here |
|---|---|
| `https://telegram.e-chat.tech/api/SendMessage.php` | `{server}/echat/telegram/api/SendMessage.php` (also `EditMessage.php`, `DeleteMessage.php`) |
| `Api: <e-chat key>` header | `Api: <TELEGRAM_API_TOKEN>` |
| `user.number` | must be the logged-in account's phone |
| webhooks set up in e-chat's dashboard | `TELEGRAM_ECHAT_WEBHOOK_URL=https://<crm>/webhooks/telegram`, or `POST /telegram/webhooks` with `"format": "echat"` |

What it does:

- Responses are e-chat's `{"status": "SUCCESS"|"ERROR", "description": ...}` with
  e-chat's error wording (`User does not exist`, `Too many requests. try again
  later`, …), which e-chat clients use to choose between retry and fallback.
- A message sent with `message.id` is answered by an `OutgoingMessageStatus`
  webhook carrying that ID, not echoed back. Resending the same ID does not send
  twice. Edit and Delete accept that ID.
- Incoming messages, and messages sent from your phone (`direction: outgoing`),
  arrive as e-chat `IncomingMessage` webhooks with `message.id` =
  `<peer>_<telegram_id>`; an edit repeats the same ID.

Limits:

- `file_path` is sent as a file (see "Sending a file" above); incoming media
  arrive as `type: media` with `media` = the signed download URL. Set
  `TELEGRAM_PUBLIC_URL` to an `https` address the CRM can reach.
- The link from your message IDs to Telegram's is kept in memory (last 10,000):
  after a restart, edits and deletes of earlier messages answer `Message not found`.
- Edits made on the phone to messages sent through the API are not forwarded.
- Reactions and deletions are not sent: e-chat has no such webhooks.

## WhatsApp

Exposes **your own WhatsApp account** over HTTP, linked as a companion device
by QR code, like WhatsApp Web, through
[whatsmeow](https://github.com/tulir/whatsmeow).

> **Ban risk:** whatsmeow is an unofficial client, and WhatsApp bans numbers
> that look like bulk senders. Use a number you can afford to lose, keep the
> default pacing, and avoid messaging many people who never wrote first.
> The official alternative is the WhatsApp Business Cloud API: Meta business
> verification, paid conversations, and templates outside the 24-hour window.

### Setup

```sh
export WHATSAPP_ENABLED=true
export WHATSAPP_API_TOKEN=$(openssl rand -hex 32)
go run .
```

Open `http://localhost:8080/whatsapp/login?token=$WHATSAPP_API_TOKEN` and scan
the code in WhatsApp → Settings → Linked devices → Link a device. The device
keys are saved to `whatsapp.db` (SQLite, mode 0600, in `.gitignore`) and reused
on restart. Unlinking the device on the phone logs the server out.

| Variable | Required | Default | Purpose |
|---|---|---|---|
| `WHATSAPP_ENABLED` | yes | – | `true` turns WhatsApp on |
| `WHATSAPP_API_TOKEN` | yes | – | Bearer token on `/whatsapp` routes and the `Api-Key` of the e-chat routes, at least 16 characters |
| `WHATSAPP_STORE_PATH` | no | `whatsapp.db` | Where the device keys are stored |
| `PUBLIC_URL` / `WHATSAPP_PUBLIC_URL` | for media links | none | Public base URL of this server; without it messages carry no `media.url` |
| `WHATSAPP_MEDIA_SECRET` | no | `WHATSAPP_API_TOKEN` | Key that seals media links |
| `WHATSAPP_ECHAT_WEBHOOK_URL` | no | none | Subscribes this URL to all chats in e-chat format at startup |

### Endpoints

| Method | Path | Description |
|---|---|---|
| `GET` | `/whatsapp/login` | Browser login page with the QR code |
| `GET` | `/whatsapp/login/status` | `connecting`, `logged_out`, `waiting_scan`, `authorized`, `failed`, plus `connected` |
| `POST` | `/whatsapp/login/qr` | Start a QR login |
| `GET` | `/whatsapp/login/qr.png` | Current QR code as PNG |
| `POST` | `/whatsapp/logout` | Unlink this device |
| `POST` | `/whatsapp/chats/:peer/messages` | Send `{"text", "file_url", "reply_to", "client_id"}` |
| `PATCH` | `/whatsapp/chats/:peer/messages/:id` | Edit your message (WhatsApp allows 20 minutes) |
| `DELETE` | `/whatsapp/chats/:peer/messages/:id` | Delete your message for everyone |
| `PUT` / `DELETE` | `/whatsapp/chats/:peer/messages/:id/reaction` | Set (`{"emoji": "👍"}`) or remove your reaction |
| `POST` / `GET` | `/whatsapp/webhooks` | Subscribe / list, as for Telegram |
| `DELETE` | `/whatsapp/webhooks/:id` | Unsubscribe |
| `GET` | `/a/:account/whatsapp/media/:token/:name` | Download a message's file. No token: the link is sealed (it is the `media.url` of a message) |

`:peer` is a phone number (`+380…` or digits) or a JID (`…@s.whatsapp.net`).
A number is checked against WhatsApp before the first send (paced, and the
result is cached).

How it differs from Telegram:

- **No chat list and no history.** WhatsApp keeps messages on the phone, not
  on a server a linked device can query, and this server stores nothing. Use
  webhooks to receive messages.
- **Direct chats only.** Groups, status updates and channels are not forwarded.
- **Hidden numbers.** WhatsApp may address people by LID (a private ID). The
  number is filled in from the message or the device store when WhatsApp
  provides it; otherwise `peer.phone` is empty and the e-chat webhook skips the
  message.
- **Media links carry the file's key.** WhatsApp cannot look a message up by
  ID, so `media.url` holds the file's server path and decryption key, sealed
  with AES-GCM. Nothing is stored. WhatsApp deletes media after a few weeks,
  and then the link answers 410.
- **Pacing is stricter.** WhatsApp bans instead of asking you to wait. Sends:
  a burst of 3, then 1 every 2 s, and 1 per second per chat. Number checks:
  a burst of 3, then 1 every 5 s. Over 30 s of queue → 429 / `Too many
  requests. try again later`.

### e-chat compatibility (WhatsApp)

| e-chat | here |
|---|---|
| `https://e-chat.tech/api/whatsapp/v1` | `{this server}/echat/whatsapp/v1` |
| `Api-Key: <e-chat key>` | `Api-Key: <WHATSAPP_API_TOKEN>` |
| webhooks set up in e-chat's dashboard | `WHATSAPP_ECHAT_WEBHOOK_URL=https://<crm>/webhooks/whatsapp` |

- `POST /messages/send` (`{number, message: {id, text, file}, contact: {number}}`)
  answers `SUCCESS` as soon as it is accepted, as e-chat does. The outcome
  follows as an `outgoing_message_status` webhook: `1` delivered, `2` not on
  WhatsApp (the CRM falls back to another channel), `3` send error, `4` rate
  limited or not linked. A retry with the same `message.id` is not sent twice.
- `PUT /messages/edit/:id` and `DELETE /messages/delete/:id` take the CRM's
  message ID and are confirmed by `edited_message_status` / `deleted_message_status`.
- Incoming messages and messages sent from the phone arrive as
  `incoming_message` / `outgoing_message` with `message.file` = the media link,
  whose last path segment is the file name.

Limits:

- The CRM-ID → WhatsApp-ID link is kept in memory (last 10,000), as for Telegram.
- e-chat's `message.type` values for media (`image`, `video`, `audio`,
  `document`, …) and `timestamp` format are our best guess; compare with a real
  e-chat webhook on staging.

## Messenger roadmap

Done so far:

- [x] Address peers by phone number (`contacts.resolvePhone`; only works when the person's privacy settings allow it or they are in your contacts)
- [x] Receive messages in real time: gotd updates manager → `UpdateNewMessage` → in-memory pub/sub hub
- [x] Webhooks: subscribe a URL to one peer or all chats; HMAC-signed deliveries, retries with backoff, per-subscriber queue so a slow endpoint cannot block others
- [x] Media metadata on messages; the Telegram service chat (login codes) is never exposed

- [x] e-chat compatible Telegram API and webhooks (see above)
- [x] Sending files (`file_url` / `file_path`) and signed download URLs for incoming media
- [x] Pacing of Telegram calls: per-kind and per-chat token buckets, bounded queue, `FLOOD_WAIT` handling

Next, before easy_crm_backend switches from e-chat:

- [ ] easy_crm_backend: read the Telegram base URL from an env variable instead of the hardcoded `https://telegram.e-chat.tech/api`
- [ ] Test on staging against easy_crm_backend, with a real customer conversation:
  - [ ] send from the CRM → delivered status, no duplicate message, retry does not double-send
  - [ ] edit and delete from the CRM
  - [ ] incoming message, reply (`reply_to`), and an edit from the customer
  - [ ] message sent from the phone shows up as a manager message
  - [ ] error fallback: unknown user, wrong key, busy (429) → expected CRM retry/fallback
  - [ ] attachment from the CRM arrives; customer's photo/document opens from the CRM via `media`
  - [ ] compare one real e-chat webhook with ours (especially `sender.id`) so existing customers still match
- [ ] Keep the CRM-ID → Telegram-ID link across restarts, or accept the limit
- [x] Several accounts in one server (one per store and messenger), picked by API token
- [x] Deploy to Hetzner next to easy_crm: CI-built binary, systemd user service, nginx + certbot, `/health`, rollback ([devops/DEPLOYMENT.md](devops/DEPLOYMENT.md))
- [ ] Do the one-time server setup and the first staging deploy
- [ ] Alert when an account is logged out, banned or disconnected (from `GET /accounts`)

WhatsApp:

- [x] QR linking, text and file sending, edit, delete, reactions, webhooks, sealed media links, pacing
- [x] e-chat compatible WhatsApp API (asynchronous, with status webhooks)
- [ ] Live test with a spare number: link, send/receive text and files, edit/delete/react, a LID-addressed contact
- [ ] Pairing by phone code (`PairPhone`) for servers without a screen
- [ ] Delivery and read receipts as `message.status` events
- [ ] easy_crm_backend: WhatsApp base URL from an env variable; staging test like Telegram's, plus status `2` → fallback

What comes next (scoped tokens, SSE, …) is in the roadmap below.

## Roadmap

The tasks skip language basics and target what separates a Go mid/senior from
a senior in another language: concurrency, `context`, error design, small
interfaces, the standard library, and profiling. Each one is grounded in this
gateway, so it ends in something you can demo or measure. Do the milestones in
order; later ones build on earlier ones. Ticked items are already in the code:
read them as worked examples.

### 0. Fix what is already here

- [x] `gofmt`, `go mod tidy`, commit `go.sum`
- [x] The server ignored Ctrl+C because `router.Run` never returned; now an `http.Server` shuts down on the signal
- [ ] Prove there are no data races: `go run -race .`, then load `POST /telegram/dialogs/:peer/messages` with `hey` while chatting from your phone and subscribing/unsubscribing webhooks
- [ ] The access-hash cache (`Service.peers`) grows forever. Bound it (LRU) or write down why it does not matter
- [ ] Load `.env` explicitly at startup instead of relying on the shell, and fail fast on a malformed `TELEGRAM_APP_ID` instead of silently disabling Telegram

### 1. Project structure and idiomatic design

- [x] Extract what messengers share into small packages: `internal/webhook` (hub), `internal/lru`, `internal/ratelimit`, `internal/remotefile`, `internal/echat`. No `utils`, `models` or `helpers` packages
- [ ] Move `main.go` to `cmd/api/main.go`
- [ ] Handlers depend on small interfaces **declared next to the handlers** (`MessageSender`, `DialogLister`), not on `*telegram.Service` (the opposite of the Java habit)
- [ ] Constructor injection by hand, no DI framework: `NewServer(cfg, telegram, hub, logger)`
- [ ] Config from environment variables into a typed struct (`Addr`, `Telegram{AppID, AppHash, SessionPath, APIToken}`), validated at startup
- [ ] Add `golangci-lint` with `errcheck`, `govet`, `staticcheck`, `revive`, and a `Makefile` or `Taskfile`

### 2. Errors

- [x] Sentinel errors (`ErrPeerNotFound`, `ErrNotAuthorized`, …) wrapped with `%w` and inspected with `errors.Is`
- [x] One place maps domain errors to HTTP status codes (`writeError`)
- [ ] A typed error for Telegram rate limits: `FloodWaitError{RetryAfter}` (from `tgerr.AsFloodWait`), mapped to 429 with a `Retry-After` header via `errors.As`
- [ ] Consistent error response body (RFC 9457 problem details), reflected in `openapi.yaml`
- [ ] Recovery middleware that logs the panic with a stack trace and returns 500

### 3. HTTP done properly

- [x] Explicit `http.Server` with `ReadHeaderTimeout`, `WriteTimeout`, `IdleTimeout` and graceful shutdown that also waits for the Telegram client
- [ ] Opaque cursor pagination for history and dialogs instead of `before_id`
- [ ] Your own middleware: request ID, structured access log (`log/slog`), per-request timeout, CORS for the docs page
- [ ] `Idempotency-Key` on `POST …/messages` (in-memory, with TTL) so a client retry does not send the message twice
- [ ] Rewrite the router on plain `net/http` (`mux.HandleFunc("POST /telegram/dialogs/{peer}/messages", ...)`) on a branch. Decide whether gin still earns its place

### 4. Persistence (optional: the core stays a proxy)

- [ ] A `SessionStore` interface; encrypt the session file at rest (AES-GCM, key from env)
- [ ] PostgreSQL with `pgx` and hand-written SQL or `sqlc`, behind a flag: subscriptions and a delivery log. Skip ORMs
- [ ] Migrations with `goose` or `golang-migrate`
- [ ] Pass `context.Context` through every layer down to the query. Verify a cancelled request cancels its query
- [ ] Keep the in-memory store as a second implementation of the same interface
- [ ] `docker-compose.yml` for local dependencies

### 5. Testing

- [x] Table-driven tests with `t.Run` subtests and `t.Parallel()` (media mapping, webhook retries)
- [x] `httptest.NewServer` as a fake webhook receiver
- [x] A test that keeps `openapi.yaml` in sync with the registered routes
- [ ] A hand-written fake for the Telegram calls the service makes (dialogs, history, send, resolve), so every handler is testable without the network. No mocking framework
- [ ] Handler tests with `httptest.NewRecorder` for every route, including missing or wrong tokens
- [ ] A fuzz test (`func FuzzXxx`) for peer parsing and phone normalization
- [ ] Integration tests against Telegram's test DC, behind a build tag
- [ ] `go test -race -cover ./...` in CI (GitHub Actions)

### 6. Concurrency (the core of the gap)

- [x] One goroutine and bounded queue per webhook subscriber; full queue drops and counts instead of blocking the update loop
- [x] Clean stop: cancel, let in-flight deliveries end, wait for every goroutine (`Hub.Close`, `Unsubscribe`)
- [ ] Cap total outgoing deliveries across subscribers with a semaphore or worker pool
- [ ] `GET /telegram/events`: a Server-Sent Events stream on the same hub, with slow-consumer handling
- [x] Rate limiter on sending: a token bucket written by hand (GCRA, `ratelimit.go`), tested with a fake clock; honours Telegram's `FLOOD_WAIT`
- [ ] Compare it with `golang.org/x/time/rate`, and add a per-API-token limit once there are several clients
- [ ] Peer resolution cache with TTL (an LRU without TTL exists); collapse concurrent lookups of the same `@username` / `+phone` with `singleflight`
- [ ] `GET /telegram/dialogs?include=last_messages` that fetches history for N chats concurrently with `errgroup.WithContext` and a limit; the first error cancels the rest
- [ ] Deliberately leak a goroutine in the hub, detect it with `goleak` and the `pprof` goroutine profile, fix it
- [ ] `Publish` three ways (RWMutex, channel-owned map, `atomic.Pointer` to an immutable subscriber slice) and benchmark them

### 7. Performance and runtime internals

- [ ] Benchmarks with `testing.B` for `Publish` and event encoding, compared with `benchstat`
- [ ] A fake update source pumping thousands of messages per second; profile with `net/http/pprof` on a separate internal port and fix the top hotspot
- [ ] Read escape analysis output (`go build -gcflags=-m`) and remove one heap allocation from the delivery path
- [ ] Reuse JSON buffers with `sync.Pool`; measure before and after
- [ ] Capture an execution trace (`go tool trace`) and find a scheduler or GC pause
- [ ] Experiment with `GOGC` and `GOMEMLIMIT` under load

### 8. Auth and security (the "open messaging" part)

- [ ] Per-app API tokens with scopes (which peers, read and/or send), like open-banking consents; store only token hashes
- [ ] Auth middleware that puts the app identity in `context` under an unexported key type; handlers enforce scopes
- [ ] SSRF protection for webhook URLs: refuse loopback and private addresses at dial time (a custom `net.Dialer` `Control` func), unless allowed in config
- [ ] Rotate a subscription's signing secret without downtime (sign with both during a grace period)
- [ ] Request body size limits, `govulncheck` in CI

### 9. Observability and operations

- [ ] `log/slog` JSON logs carrying request ID and trace ID
- [ ] Prometheus metrics: request duration, deliveries by result, queue depth per subscriber, update lag, Telegram RPC duration
- [ ] OpenTelemetry tracing across HTTP → service → MTProto (gotd supports OTel)
- [ ] `/healthz` (liveness) and `/readyz` (readiness: Telegram connected and authorized)
- [ ] Multi-stage Dockerfile ending in `distroless`; static binary with version injected via `-ldflags`; session file on a mounted volume

### 10. Stretch

- [x] WhatsApp via [whatsmeow](https://github.com/tulir/whatsmeow) under `/whatsapp`, same QR-login model. Unofficial, so use a number you can afford to have banned
- [ ] Now that there are two, extract a common `Messenger` interface, if the handlers really share enough
- [ ] gRPC API with a server-streaming `Events` call next to REST (`buf`, interceptors)
- [ ] Transactional outbox publishing message events to NATS or Kafka, with an idempotent consumer
- [x] Generics: `webhook.Hub[K, E]` shared by messengers (peer key and event type as parameters, a `Stamper[E]` constraint), a typed `lru.Cache[K, V]`
- [ ] A CLI client in `cmd/msgctl` (`send`, `tail` events) sharing the API types

## Habits to unlearn

| Coming from | Go way |
|---|---|
| Exceptions | Errors are values; handle or wrap at each level |
| Big interfaces declared by the implementer | 1–2 method interfaces declared by the consumer |
| DI containers, annotations | Plain constructors wired in `main` |
| Deep inheritance | Composition and embedding |
| Thread pools, `async/await` | Goroutines + `context` cancellation; always know how each goroutine ends |
| Framework for everything | Standard library first, small libraries second |

## Reading alongside

- *100 Go Mistakes and How to Avoid Them* (Teiva Harsanyi)
- *Concurrency in Go* (Katherine Cox-Buday)
- [Effective Go](https://go.dev/doc/effective_go) and [Go Code Review Comments](https://go.dev/wiki/CodeReviewComments)
- [The Go Memory Model](https://go.dev/ref/mem)
