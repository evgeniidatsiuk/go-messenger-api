package docs

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/goccy/go-yaml"

	"github.com/evgeniidatsiuk/go-messenger-api/internal/telegram"
	"github.com/evgeniidatsiuk/go-messenger-api/internal/whatsapp"
)

func loadSpec(t *testing.T) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := yaml.Unmarshal(spec, &doc); err != nil {
		t.Fatalf("spec is not valid YAML: %v", err)
	}
	return doc
}

// TestRefsResolve checks every $ref points at something that exists.
func TestRefsResolve(t *testing.T) {
	doc := loadSpec(t)
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if ref, ok := x["$ref"].(string); ok {
				var node any = doc
				for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
					m, ok := node.(map[string]any)
					if !ok || m[part] == nil {
						t.Errorf("unresolved $ref %s", ref)
						return
					}
					node = m[part]
				}
			}
			for _, e := range x {
				walk(e)
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	walk(doc)
}

var ginParam = regexp.MustCompile(`:(\w+)`)

// TestSpecCoversRoutes fails when a route is added without documenting it,
// or the spec documents a route that does not exist.
func TestSpecCoversRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r)
	telegram.New(telegram.Config{AppID: 1, AppHash: "x", SessionPath: t.TempDir() + "/s.json"},
		slog.New(slog.DiscardHandler)).RegisterRoutes(r, "token")
	whatsapp.New(whatsapp.Config{}, slog.New(slog.DiscardHandler)).RegisterRoutes(r, "token")
	r.GET("/accounts", func(*gin.Context) {}) // served by the gateway, next to its token dispatch
	r.GET("/health", func(*gin.Context) {})

	paths := loadSpec(t)["paths"].(map[string]any)
	inCode := map[string]bool{}
	for _, rt := range r.Routes() {
		if strings.HasPrefix(rt.Path, "/api/docs") {
			continue
		}
		p := ginParam.ReplaceAllString(rt.Path, "{$1}")
		key := strings.ToLower(rt.Method) + " " + p
		inCode[key] = true
		ops, ok := paths[p].(map[string]any)
		if !ok || ops[strings.ToLower(rt.Method)] == nil {
			t.Errorf("route %s %s is not in openapi.yaml", rt.Method, p)
		}
	}
	for p, v := range paths {
		for m := range v.(map[string]any) {
			if m != "parameters" && !inCode[m+" "+p] {
				t.Errorf("openapi.yaml documents %s %s, which no route serves", strings.ToUpper(m), p)
			}
		}
	}
}

func TestServesDocs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r)
	for path, ctype := range map[string]string{"/api/docs": "text/html", "/api/docs/openapi.yaml": "application/yaml"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), ctype) {
			t.Errorf("GET %s = %d %q", path, w.Code, w.Header().Get("Content-Type"))
		}
	}
}
