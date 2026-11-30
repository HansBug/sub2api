package middleware

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/a6cache"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

const a6NativeCacheKey = "sub2api.a6_native_cache"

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
	details := gin.H{"type": "invalid_request_error", "code": code, "message": message}
	body := gin.H{"error": details}
	if c.Request.URL.Path == "/v1/messages" {
		body["type"] = "error"
		details["type"] = anthropicErrorType(status)
	}
	c.AbortWithStatusJSON(status, body)
}

// Route identity is determined by the native database and scheduler. Reject reserved fields before logging.
func A6NativeIngress(client *redis.Client) gin.HandlerFunc {
	cache := a6cache.New(client)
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

type a6RegistrationResolver func(context.Context, *service.Group, int64, bool) (service.A6NativeRegistration, error)

// The legacy pair remains reserved. All other groups must opt in through an
// authenticated database marker before the gateway even performs a lookup.
func A6NativeGroupAdmission(next gin.HandlerFunc, resolve a6RegistrationResolver) gin.HandlerFunc {
	legacyGroupID := a6ConfiguredID("A6_NATIVE_GROUP_ID", 2)
	legacyChannelID := a6ConfiguredID("A6_NATIVE_CHANNEL_ID", 1)
	return func(c *gin.Context) {
		key, _ := GetAPIKeyFromContext(c)
		if key == nil || key.GroupID == nil {
			next(c)
			return
		}
		group := key.Group
		registered := group != nil && group.Description == service.A6ProcurementGroupMarker
		legacy := int64(0)
		if *key.GroupID == legacyGroupID {
			legacy = legacyChannelID
		} else if !registered {
			next(c)
			return
		}
		if group == nil || *key.GroupID != group.ID || !group.IsActive() || group.ID <= 0 {
			a6RouteError(c, http.StatusForbidden, "a6_group_unavailable", "The managed model group is unavailable.")
			return
		}
		method, path := c.Request.Method, c.Request.URL.EscapedPath()
		if method == http.MethodGet && path == "/v1/usage" {
			next(c)
			return
		}
		model, valid := group.A6NativeModel()
		if !valid || resolve == nil {
			a6RouteError(c, http.StatusServiceUnavailable, "a6_group_unavailable", "The native model entitlement is unavailable.")
			return
		}
		listing := method == http.MethodGet && path == "/v1/models"
		registration, err := resolve(c.Request.Context(), group, legacy, listing)
		if err != nil || registration.ChannelID <= 0 || service.A6ProtocolPath(registration.Protocol) == "" {
			a6RouteError(c, http.StatusServiceUnavailable, "a6_group_unavailable", "The native model registration is unavailable.")
			return
		}
		if listing {
			c.Header("Cache-Control", "private, no-store")
			models := []gin.H{}
			data := gin.H{"object": "list"}
			if registration.Enabled {
				row := gin.H{"id": model, "object": "model", "created": group.CreatedAt.Unix(), "owned_by": group.Platform}
				if group.Platform == service.PlatformAnthropic {
					row["type"], row["display_name"], row["created_at"] = "model", model, group.CreatedAt.UTC().Format(time.RFC3339)
				}
				models = append(models, row)
			}
			if group.Platform == service.PlatformAnthropic {
				data["has_more"], data["first_id"], data["last_id"] = false, nil, nil
				if len(models) > 0 {
					data["first_id"], data["last_id"] = model, model
				}
			}
			data["data"] = models
			c.AbortWithStatusJSON(http.StatusOK, data)
			return
		}
		if method != http.MethodPost || path != service.A6ProtocolPath(registration.Protocol) || c.Request.URL.RawQuery != "" || c.Request.URL.ForceQuery {
			a6RouteError(c, http.StatusNotFound, "unsupported_endpoint", "The endpoint is unavailable for this group.")
			return
		}
		if !registration.Enabled {
			a6RouteError(c, http.StatusServiceUnavailable, "a6_model_closed", "The native model is unavailable.")
			return
		}
		value, _ := c.Get(a6NativeCacheKey)
		cache, _ := value.(*a6cache.Store)
		if cache == nil || key.UserID <= 0 || key.ID <= 0 {
			a6RouteError(c, http.StatusServiceUnavailable, "a6_scheduler_unavailable", "Native account scheduling is unavailable.")
			return
		}
		ctx := c.Request.Context()
		if registered {
			ctx = service.WithA6NativeProtocolScope(ctx, group.ID, registration.ChannelID, key.UserID, key.ID, model, registration.Protocol, cache, key.Key)
		} else {
			ctx = service.WithA6NativeScope(ctx, group.ID, registration.ChannelID, key.UserID, key.ID, model, cache, key.Key)
		}
		c.Request = c.Request.WithContext(ctx)
		next(c)
	}
}
