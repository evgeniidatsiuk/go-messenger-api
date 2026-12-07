// Package docs serves the OpenAPI spec and a Swagger UI for it.
package docs

import (
	_ "embed"
	"net/http"

	"github.com/gin-gonic/gin"
)

//go:embed openapi.yaml
var spec []byte

const swaggerUIVersion = "5.30.2"

// Register mounts GET /api/docs (Swagger UI) and GET /api/docs/openapi.yaml.
// The docs are public: they describe the API, they do not call it, and
// "Try it out" still needs the bearer token.
func Register(r gin.IRouter) {
	r.GET("/api/docs/openapi.yaml", func(c *gin.Context) {
		c.Data(http.StatusOK, "application/yaml; charset=utf-8", spec)
	})
	r.GET("/api/docs", func(c *gin.Context) {
		c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(page))
	})
}

const page = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>go-messenger-api documentation</title>
<link rel="stylesheet" href="https://unpkg.com/swagger-ui-dist@` + swaggerUIVersion + `/swagger-ui.css">
<style>
  .swagger-ui .topbar { display: none }
  .swagger-ui .info .title { color: #2c3e50; font-size: 36px; }
  .swagger-ui .info .description { font-size: 16px; line-height: 1.6; }
  .swagger-ui .scheme-container { background: #f8f9fa; padding: 20px; border-radius: 8px; }
</style>
</head>
<body>
<div id="swagger-ui"></div>
<script src="https://unpkg.com/swagger-ui-dist@` + swaggerUIVersion + `/swagger-ui-bundle.js" crossorigin></script>
<script>
  window.ui = SwaggerUIBundle({
    url: "/api/docs/openapi.yaml",
    dom_id: "#swagger-ui",
    persistAuthorization: true,
    docExpansion: "list",
    filter: true,
    showRequestDuration: true,
    syntaxHighlight: { activate: true, theme: "monokai" },
  });
</script>
</body>
</html>`
