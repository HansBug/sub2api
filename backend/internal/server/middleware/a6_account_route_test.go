package middleware

import (
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestA6NativeNoExternalRouteHints(t *testing.T) {
	t.Setenv("A6_NATIVE_GROUP_ID", "2")
	t.Setenv("A6_NATIVE_CHANNEL_ID", "1")
	t.Setenv("A6_ROUTE_SECRET", "")
	r := gin.New()
	r.Use(A6NativeIngress(&redis.Client{}))
	r.Use(func(c *gin.Context) {
		gid, _ := strconv.ParseInt(c.GetHeader("Test-Group"), 10, 64)
		key := &service.APIKey{ID: 12, UserID: 42}
		if gid != 0 {
			key.GroupID = &gid
			key.Group = &service.Group{ID: gid, Status: service.StatusActive, Platform: service.PlatformOpenAI, ModelAllowlist: service.GroupModelAllowlist{Enabled: true, Models: []string{"gpt-6.2-astra"}}}
		}
		c.Set(string(ContextKeyAPIKey), key)
		c.Next()
	})
	r.Use(A6NativeGroupAdmission(func(c *gin.Context) { c.Next() }))
	r.POST("/v1/responses", func(c *gin.Context) {
		if service.HasA6AccountRoute(c.Request.Context()) {
			c.Status(202)
		} else {
			c.Status(204)
		}
	})
	r.GET("/v1/models", func(c *gin.Context) { c.Status(204) })
	run := func(method, path, gid string, hint bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader("{}"))
		req.Header.Set("Test-Group", gid)
		if hint {
			req.Header.Set("X-A6-Route-Signature", strings.Repeat("a", 64))
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	require.Equal(t, 202, run(http.MethodPost, "/v1/responses", "2", false).Code)
	require.Equal(t, 204, run(http.MethodPost, "/v1/responses", "3", false).Code)
	for _, g := range []string{"2", "3", ""} {
		require.Equal(t, 403, run(http.MethodPost, "/v1/responses", g, true).Code)
	}
	list := run(http.MethodGet, "/v1/models", "2", false)
	require.Equal(t, 200, list.Code)
	require.Contains(t, list.Body.String(), "gpt-6.2-astra")
	require.Empty(t, list.Header().Get("X-A6-Authenticated-Group"))
}
