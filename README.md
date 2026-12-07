# go-messenger-api

A blog API used as a vehicle for learning production-grade Go.

Run it: `go run .` → `http://localhost:8080/posts`

## Roadmap

The tasks skip language basics and target what separates a Go mid/senior from
a senior in another language: concurrency, `context`, error design, small
interfaces, the standard library, and profiling. Each milestone ends in
something you can demo or measure. Do them in order; later ones build on
earlier ones.

### 0. Fix what is already here

- [ ] Run `gofmt` (the file uses spaces; Go uses tabs) and set up format-on-save
- [ ] Run `go mod tidy`: gin is marked `// indirect` although it is imported directly, and `go.sum` is not committed
- [ ] `addPost` returns silently on a bad body. Return a 400 with a JSON error
- [ ] `posts` is a global slice mutated from concurrent handlers. Prove the data race with `go run -race .` and a parallel load (`hey` or `vegeta`), then fix it with `sync.RWMutex`
- [ ] Check the error from `router.Run`
- [ ] Make `CreatedAt` a `time.Time` and generate `ID` on the server (UUID)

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
