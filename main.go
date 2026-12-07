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
	"github.com/google/uuid"
)

// post represents data about a blog post.
type post struct {
	ID        uuid.UUID `json:"id"`
	Title     string    `json:"title"`
	Author    string    `json:"author"`
	CreatedAt time.Time `json:"created_at"`
}

// posts slice to seed blog post data.
var posts = []post{
	{ID: uuid.New(), Title: "First Post", Author: "Author One", CreatedAt: time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)},
	{ID: uuid.New(), Title: "Second Post", Author: "Author Two", CreatedAt: time.Now()},
	{ID: uuid.New(), Title: "Third Post", Author: "Author Three", CreatedAt: time.Now()},
}

// getPosts responds with the list of all posts as JSON.
func getPosts(c *gin.Context) {
	c.IndentedJSON(http.StatusOK, posts)
}

func addPost(c *gin.Context) {
	var newPost post

	if err := c.BindJSON(&newPost); err != nil {
		c.IndentedJSON(http.StatusBadRequest, gin.H{"message": err.Error()})
		return
	}

	newPost.ID = uuid.New()
	newPost.CreatedAt = time.Now()

	posts = append(posts, newPost)
	c.IndentedJSON(http.StatusCreated, newPost)
}

func getPostByID(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.IndentedJSON(http.StatusBadRequest, gin.H{"message": "invalid UUID"})
		return
	}

	for _, p := range posts {
		if p.ID == id {
			c.IndentedJSON(http.StatusOK, p)
			return
		}
	}

	c.IndentedJSON(http.StatusNotFound, gin.H{"message": "post not found"})
}

// main function to set up the router and routes.
func main() {
	router := gin.Default()
	router.GET("/posts", getPosts)
	router.GET("/posts/:id", getPostByID)
	router.POST("/posts", addPost)
	docs.Register(router)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	setupTelegram(ctx, router)

	if err := router.Run("localhost:8080"); err != nil {
		log.Fatal(err)
	}
}

// setupTelegram mounts /telegram routes when TELEGRAM_APP_ID and
// TELEGRAM_APP_HASH are set (get them at https://my.telegram.org).
func setupTelegram(ctx context.Context, router *gin.Engine) {
	appHash := os.Getenv("TELEGRAM_APP_HASH")
	appID, err := strconv.Atoi(os.Getenv("TELEGRAM_APP_ID"))
	if err != nil || appHash == "" {
		log.Println("telegram disabled: set TELEGRAM_APP_ID and TELEGRAM_APP_HASH to enable it")
		return
	}
	sessionPath := os.Getenv("TELEGRAM_SESSION_PATH")
	if sessionPath == "" {
		sessionPath = "telegram.session.json"
	}
	apiToken := os.Getenv("TELEGRAM_API_TOKEN")
	if apiToken == "" {
		log.Println("warning: TELEGRAM_API_TOKEN is not set; anyone who can reach this server can read and send your Telegram messages")
	}

	svc := telegram.New(telegram.Config{AppID: appID, AppHash: appHash, SessionPath: sessionPath}, slog.Default())
	go func() {
		if err := svc.Run(ctx); err != nil && ctx.Err() == nil {
			log.Printf("telegram client stopped: %v", err)
		}
	}()
	svc.RegisterRoutes(router, apiToken)
}
