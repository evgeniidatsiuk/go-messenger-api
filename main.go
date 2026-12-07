package main

import (
	"context"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/evgeniidatsiuk/go-messenger-api/internal/docs"
	"github.com/evgeniidatsiuk/go-messenger-api/internal/telegram"

	"github.com/gin-gonic/gin"
)

// main wires the router, docs and messenger integrations.
func main() {
	router := gin.Default()
	docs.Register(router)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	telegramDone := setupTelegram(ctx, router)

	srv := &http.Server{
		Addr:              "localhost:8080",
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      60 * time.Second, // the 2FA password call may wait up to 30 s
		IdleTimeout:       2 * time.Minute,
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe() }()
	log.Printf("listening on http://%s (docs at /api/docs)", srv.Addr)

	select {
	case err := <-serveErr:
		log.Fatal(err) // e.g. the port is taken
	case <-ctx.Done():
	}
	stop() // a second Ctrl+C now kills the process immediately
	log.Println("shutting down")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("http shutdown: %v", err)
	}
	select {
	case <-telegramDone:
	case <-shutdownCtx.Done():
		log.Println("telegram did not stop in time")
	}
}

// setupTelegram mounts /telegram routes when TELEGRAM_APP_ID and
// TELEGRAM_APP_HASH are set (get them at https://my.telegram.org). The
// returned channel is closed once the client has stopped after ctx ends.
func setupTelegram(ctx context.Context, router *gin.Engine) <-chan struct{} {
	done := make(chan struct{})
	appHash := os.Getenv("TELEGRAM_APP_HASH")
	appID, err := strconv.Atoi(os.Getenv("TELEGRAM_APP_ID"))
	if err != nil || appHash == "" {
		log.Println("telegram disabled: set TELEGRAM_APP_ID and TELEGRAM_APP_HASH to enable it")
		close(done)
		return done
	}
	sessionPath := os.Getenv("TELEGRAM_SESSION_PATH")
	if sessionPath == "" {
		sessionPath = "telegram.session.json"
	}
	apiToken := os.Getenv("TELEGRAM_API_TOKEN")
	if apiToken == "" {
		log.Println("warning: TELEGRAM_API_TOKEN is not set; anyone who can reach this server can read and send your Telegram messages")
	}

	mediaSecret := os.Getenv("TELEGRAM_MEDIA_SECRET")
	if mediaSecret == "" {
		mediaSecret = apiToken // media links stay valid across restarts
	}
	svc := telegram.New(telegram.Config{
		AppID: appID, AppHash: appHash, SessionPath: sessionPath,
		PublicURL:   os.Getenv("TELEGRAM_PUBLIC_URL"),
		MediaSecret: mediaSecret,
	}, slog.Default())
	go func() {
		defer close(done)
		if err := svc.Run(ctx); err != nil && ctx.Err() == nil {
			log.Printf("telegram client stopped: %v", err)
		}
	}()
	svc.RegisterRoutes(router, apiToken)

	// An e-chat client (e.g. easy_crm_backend) gets its webhooks here.
	if url := os.Getenv("TELEGRAM_ECHAT_WEBHOOK_URL"); url != "" {
		if _, err := svc.Subscribe(ctx, url, "*", telegram.FormatEchat); err != nil {
			log.Fatalf("TELEGRAM_ECHAT_WEBHOOK_URL: %v", err)
		}
		log.Printf("e-chat webhooks → %s", url)
	}
	return done
}
