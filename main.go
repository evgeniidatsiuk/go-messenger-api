package main

import (
	"context"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/evgeniidatsiuk/go-messenger-api/internal/docs"
	"github.com/evgeniidatsiuk/go-messenger-api/internal/gateway"
)

// main loads the accounts, mounts them with the docs, and serves until
// interrupted.
func main() {
	cfg, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}
	gw, err := gateway.New(cfg, slog.Default())
	if err != nil {
		log.Fatal(err)
	}
	router := gin.Default()
	docs.Register(router)
	gw.Mount(router)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	accountsDone := make(chan struct{})
	go func() {
		defer close(accountsDone)
		if err := gw.Run(ctx); err != nil {
			log.Fatal(err)
		}
	}()

	srv := &http.Server{
		Addr:              or(os.Getenv("ADDR"), "localhost:8080"),
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      2 * time.Minute, // media downloads, and the 2FA password call may wait 30 s
		IdleTimeout:       2 * time.Minute,
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe() }()
	log.Printf("go-messenger-api %s listening on http://%s with %d account(s) (docs at /api/docs)", gateway.Version, srv.Addr, len(cfg.Accounts))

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
	case <-accountsDone:
	case <-shutdownCtx.Done():
		log.Println("accounts did not stop in time")
	}
}

// loadConfig reads the accounts from ACCOUNTS_FILE, or builds one Telegram
// and one WhatsApp account from the TELEGRAM_* and WHATSAPP_* variables.
func loadConfig() (gateway.Config, error) {
	if path := os.Getenv("ACCOUNTS_FILE"); path != "" {
		return gateway.Load(path, os.Getenv)
	}
	return gateway.FromEnv(os.Getenv)
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
