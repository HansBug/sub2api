package middleware

import (
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

const a6NativeCacheKey = "sub2api.a6_native_cache"

var a6ExactPublicModel = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$")
var a6LegacyModel = regexp.MustCompile("(?i)^a6-s[0-9]+-")

func a6ConfiguredID(name string, fallback int64) int64 {
	value := os.Getenv(name)
	if value == "" {
		return fallback
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < 1 || strconv.FormatInt(n, 10) != value {
		panic(name + " must be a positive decimal ID")
	}
	return n
}

func a6RouteError(c *gin.Context, status int, code, message string) {
	c.AbortWithStatusJSON(status, gin.H{"error": gin.H{"type": "invalid_request_error", "code": code, "message": message}})
}

// Route identity is determined by the native database and scheduler. Reject reserved fields before logging.
func A6NativeIngress(cache *redis.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		hint := false
		for key := range c.Request.Header {
			if strings.HasPrefix(strings.ToLower(key), "x-a6-route-") {
				delete(c.Request.Header, key)
				hint = true
			}
			if strings.EqualFold(key, "X-A6-Authenticated-Group") {
				delete(c.Request.Header, key)
			}
		}
		if hint {
			a6RouteError(c, http.StatusForbidden, "a6_route_hint_forbidden", "Account routing headers are not accepted.")
			return
		}
		c.Set(a6NativeCacheKey, cache)
		c.Next()
	}
}

// Install the native scheduler only after native API-key authentication. Other groups retain their usual path.
func A6NativeGroupAdmission(next gin.HandlerFunc) gin.HandlerFunc {
	groupID := a6ConfiguredID("A6_NATIVE_GROUP_ID", 2)
	channelID := a6ConfiguredID("A6_NATIVE_CHANNEL_ID", 1)
	return func(c *gin.Context) {
		key, _ := GetAPIKeyFromContext(c)
		if key == nil || key.GroupID == nil || *key.GroupID != groupID {
			next(c)
			return
		}
		if key.Group == nil || key.Group.ID != groupID || key.Group.Platform != service.PlatformOpenAI || !key.Group.IsActive() {
			a6RouteError(c, http.StatusForbidden, "a6_group_unavailable", "The managed model group is unavailable.")
			return
		}
		method, path := c.Request.Method, c.Request.URL.EscapedPath()
		if method == http.MethodGet && path == "/v1/usage" {
			next(c)
			return
		}
		allow := key.Group.ModelAllowlist
		if !allow.Enabled || len(allow.Models) != 1 || !a6ExactPublicModel.MatchString(allow.Models[0]) || a6LegacyModel.MatchString(allow.Models[0]) {
			a6RouteError(c, http.StatusServiceUnavailable, "a6_group_unavailable", "The native model entitlement is unavailable.")
			return
		}
		model := allow.Models[0]
		if method == http.MethodGet && path == "/v1/models" {
			c.Header("Cache-Control", "private, no-store")
			c.AbortWithStatusJSON(http.StatusOK, gin.H{"object": "list", "data": []gin.H{{"id": model, "object": "model", "created": key.Group.CreatedAt.Unix(), "owned_by": "openai"}}})
			return
		}
		if method != http.MethodPost || path != "/v1/responses" || c.Request.URL.RawQuery != "" || c.Request.URL.ForceQuery {
			a6RouteError(c, http.StatusNotFound, "unsupported_endpoint", "Use the native /v1/responses endpoint for this group.")
			return
		}
		value, _ := c.Get(a6NativeCacheKey)
		cache, _ := value.(*redis.Client)
		if cache == nil || key.UserID <= 0 || key.ID <= 0 {
			a6RouteError(c, http.StatusServiceUnavailable, "a6_scheduler_unavailable", "Native account scheduling is unavailable.")
			return
		}
		c.Request = c.Request.WithContext(service.WithA6NativeScope(c.Request.Context(), groupID, channelID, key.UserID, key.ID, model, cache, key.Key))
		next(c)
	}
}
