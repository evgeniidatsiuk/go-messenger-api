# go-messenger-api

An "open messaging" HTTP gateway for personal messenger accounts (Telegram
now, WhatsApp next), also used as a vehicle for learning production-grade Go.

Run it: `go run .` → `http://localhost:8080/api/docs`

API docs: `http://localhost:8080/api/docs` (Swagger UI; spec at
[`internal/docs/openapi.yaml`](internal/docs/openapi.yaml), served at
`/api/docs/openapi.yaml`). A test fails if a route is added without being
documented.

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
| `TELEGRAM_API_TOKEN` | strongly advised | none (open!) | Bearer token required on every `/telegram` route |
| `TELEGRAM_SESSION_PATH` | no | `telegram.session.json` | Where the auth key is stored |

> **Security:** the session file grants full access to the account. It is in
> `.gitignore`; never commit or share it. Without `TELEGRAM_API_TOKEN`, anyone
> who can reach the server can read and send your messages.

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
| `POST` | `/telegram/dialogs/:peer/messages` | Send `{"text": "..."}` (max 4096 chars) |
| `POST` | `/telegram/webhooks` | Subscribe: `{"url": "https://...", "peer": "+380..."}`; returns the signing `secret` once |
| `GET` | `/telegram/webhooks` | List subscriptions with delivered / failed / dropped counters |
| `DELETE` | `/telegram/webhooks/:id` | Unsubscribe |

`:peer` is a numeric user ID (from `/dialogs`), a `@username` or a `+phone`
number. The Telegram service chat (777000) carries login codes, so it is never
listed, read, written to or forwarded. Media messages carry a `media` object
(`type`: photo, video, voice, sticker, document, …, plus file name, size,
duration); the caption is in `text`, and files are not downloaded. A phone number resolves only if the person is in your contacts or
lets anyone find them by number, and Telegram rate-limits these lookups.

```sh
curl -H "Authorization: Bearer $TELEGRAM_API_TOKEN" \
     -d '{"text":"hello"}' localhost:8080/telegram/dialogs/@durov/messages
```

### Webhooks

The API is a pure proxy ("open messaging"): it stores nothing besides the
session file. Subscriptions live in memory and are lost on restart, so
subscribers should re-register on startup.

Subscribe to one chat (`peer` as above) or to every private chat (`"*"` or
omitted). Each new message, incoming or outgoing, including those sent from
your phone, is POSTed as:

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

### Messenger roadmap

- [x] Address peers by phone number (`contacts.resolvePhone`; only works when the person's privacy settings allow it or they are in your contacts)
- [x] Receive messages in real time: gotd updates manager → `UpdateNewMessage` → in-memory pub/sub hub
- [x] Webhooks: subscribe a URL to one peer or all chats; HMAC-signed deliveries, retries with backoff, per-subscriber queue so a slow endpoint cannot block others
- [ ] Per-app API tokens with scopes (which peers, read and/or send), like open-banking consents
- [ ] Optionally persist subscriptions (deliberately in-memory for now)
- [ ] SSE/WebSocket stream as an alternative to webhooks for browser clients
- [ ] WhatsApp via [whatsmeow](https://github.com/tulir/whatsmeow): same QR-login model and route shape under `/whatsapp`. Unofficial, so use a number you can afford to have banned
- [ ] Extract a common `Messenger` interface once two implementations exist (not before)

## Roadmap

The tasks skip language basics and target what separates a Go mid/senior from
a senior in another language: concurrency, `context`, error design, small
interfaces, the standard library, and profiling. Each milestone ends in
something you can demo or measure. Do them in order; later ones build on
earlier ones.

### 0. Fix what is already here

- [x] Run `gofmt` (the file uses spaces; Go uses tabs) and set up format-on-save
- [x] Run `go mod tidy`: gin is marked `// indirect` although it is imported directly, and `go.sum` is not committed
- [x] `addPost` returns silently on a bad body. Return a 400 with a JSON error
- [ ] `posts` is a global slice mutated from concurrent handlers. Prove the data race with `go run -race .` and a parallel load (`hey` or `vegeta`), then fix it with `sync.RWMutex`
- [x] Check the error from `router.Run`
- [x] Make `CreatedAt` a `time.Time` and generate `ID` on the server (UUID)

### 1. Project structure and idiomatic design

- [ ] Split into `cmd/api/main.go` and `internal/{post,http,storage}`. No `utils`, `models` or `helpers` packages
- [ ] Define a `PostStore` interface **in the package that consumes it**, not next to the implementation (the opposite of the Java habit)
- [ ] Constructor injection by hand, no DI framework: `NewServer(store, logger)`
- [ ] No global state: everything hangs off a struct built in `main`
- [ ] Config from environment variables into a typed struct, validated at startup
- [ ] Add `golangci-lint` with `errcheck`, `govet`, `staticcheck`, `revive`, and a `Makefile` or `Taskfile`

### 2. Errors

- [ ] Sentinel errors (`ErrNotFound`) and a typed error (`ValidationError` with fields)
- [ ] Wrap with `fmt.Errorf("...: %w", err)`; inspect with `errors.Is` / `errors.As`
- [ ] One place that maps domain errors to HTTP status codes; handlers never choose a status for an error themselves
- [ ] Consistent error response body (RFC 9457 problem details)
- [ ] Recovery middleware that logs the panic with a stack trace and returns 500

### 3. HTTP done properly

- [ ] Full CRUD plus `PATCH`, with request validation
- [ ] Cursor pagination, filtering by author, sorting
- [ ] Your own middleware: request ID, structured access log (`log/slog`), timeout, CORS
- [ ] Explicit `http.Server` with `ReadTimeout`, `WriteTimeout`, `IdleTimeout` (the defaults are infinite)
- [ ] Graceful shutdown: `signal.NotifyContext` + `server.Shutdown(ctx)`, draining in-flight requests
- [ ] Rewrite the router on plain `net/http` (`mux.HandleFunc("GET /posts/{id}", ...)`) on a branch. Decide whether gin still earns its place

### 4. Persistence

- [ ] PostgreSQL with `pgx` and hand-written SQL, or `sqlc`. Skip ORMs for now
- [ ] Migrations with `goose` or `golang-migrate`
- [ ] Pass `context.Context` through every layer down to the query. Verify a cancelled request cancels its query
- [ ] Tune the connection pool (`MaxConns`, lifetimes) and watch it under load
- [ ] Transactions through a `WithTx(ctx, func(tx) error)` helper
- [ ] Add `Author` and `Comment` entities; solve the N+1 on `GET /posts?include=comments`
- [ ] Keep the in-memory store as a second `PostStore` implementation
- [ ] `docker-compose.yml` for local dependencies

### 5. Testing

- [ ] Table-driven tests with `t.Run` subtests and `t.Parallel()`
- [ ] Handler tests with `httptest.NewRecorder` and `httptest.NewServer`
- [ ] Hand-written fakes for `PostStore`. No mocking framework
- [ ] Integration tests against real Postgres with `testcontainers-go`, behind a build tag
- [ ] One contract test suite run against both store implementations
- [ ] A fuzz test (`func FuzzXxx`) for slug generation or the pagination cursor parser
- [ ] `go test -race -cover ./...` in CI (GitHub Actions)

### 6. Concurrency (the core of the gap)

- [ ] Background worker pool: on post creation, enqueue jobs (render markdown, compute reading time, send a webhook) to a bounded channel consumed by N goroutines
- [ ] Shut the pool down cleanly: stop accepting, drain, wait with `sync.WaitGroup`, give up when the context deadline hits
- [ ] `GET /posts/:id/summary` that fans out to three sources concurrently with `errgroup.WithContext`; the first error cancels the others
- [ ] Per-client rate limiter middleware: write a token bucket yourself, then compare with `golang.org/x/time/rate`
- [ ] In-memory cache with TTL in front of the store; prevent cache stampede with `singleflight`
- [ ] Server-Sent Events endpoint streaming new posts: a pub/sub hub with one goroutine per subscriber and slow-consumer handling
- [ ] Deliberately write a goroutine leak, detect it with `goleak` and `pprof`'s goroutine profile, fix it
- [ ] Solve one problem three ways (mutex, channel, `sync/atomic`) and benchmark them

### 7. Performance and runtime internals

- [ ] Benchmarks with `testing.B`, compared with `benchstat`
- [ ] Expose `net/http/pprof` on a separate internal port; take CPU and heap profiles under load and fix the top hotspot
- [ ] Read escape analysis output (`go build -gcflags=-m`) and remove one heap allocation from a hot path
- [ ] Reduce allocations in JSON encoding with `sync.Pool`; measure before and after
- [ ] Capture an execution trace (`go tool trace`) and find a scheduler or GC pause
- [ ] Experiment with `GOGC` and `GOMEMLIMIT` under load

### 8. Auth and security

- [ ] Users with `bcrypt`/`argon2id` password hashes, JWT access tokens plus rotating refresh tokens
- [ ] Auth middleware that puts the user in `context` under an unexported key type
- [ ] Authorization: only the author edits or deletes a post
- [ ] Request body size limits, `govulncheck` in CI

### 9. Observability and operations

- [ ] `log/slog` JSON logs carrying request ID and trace ID
- [ ] Prometheus metrics: request duration histogram, in-flight gauge, pool stats, queue depth
- [ ] OpenTelemetry tracing across HTTP → service → DB
- [ ] `/healthz` (liveness) and `/readyz` (readiness, checks the DB)
- [ ] Multi-stage Dockerfile ending in `distroless` or `scratch`; static binary with version injected via `-ldflags`

### 10. Stretch

- [ ] gRPC API for the same service next to REST (`buf`, interceptors, streaming)
- [ ] Transactional outbox publishing post events to NATS or Kafka, with an idempotent consumer
- [ ] Generics: a typed `Cache[K, V]` and a `Paginated[T]` response
- [ ] Full-text search over posts (Postgres `tsvector`)
- [ ] A CLI client in `cmd/blogctl` sharing the API types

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
