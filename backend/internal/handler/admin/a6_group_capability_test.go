package admin

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler/dto"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type a6AdminGroupRead struct {
	service.AdminService
	group *service.Group
}

func (r a6AdminGroupRead) GetGroup(_ context.Context, _ int64) (*service.Group, error) {
	return r.group, nil
}

func TestA6AdminGroupReadReportsBinaryGateCapability(t *testing.T) {
	for _, mode := range []string{config.RunModeStandard, config.RunModeSimple} {
		for _, description := range []string{"ordinary group", service.A6ProcurementGroupMarker} {
			t.Run(mode+"/"+description, func(t *testing.T) {
				g := &service.Group{ID: 31, Name: "Fixture Group", Description: description, Platform: service.PlatformOpenAI, Status: service.StatusActive}
				h := NewGroupHandlerWithConfig(a6AdminGroupRead{group: g}, nil, nil, &config.Config{RunMode: mode})
				r := gin.New()
				r.GET("/api/v1/admin/groups/:id", h.GetByID)
				w := httptest.NewRecorder()
				r.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/admin/groups/31", nil))
				require.Equal(t, 200, w.Code)
				require.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
				var reply struct {
					Data map[string]any `json:"data"`
				}
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &reply))
				require.Equal(t, float64(1), reply.Data["a6_procurement_gate_version"])
				require.Equal(t, description, reply.Data["description"])
				public, err := json.Marshal(dto.GroupFromService(g))
				require.NoError(t, err)
				require.NotContains(t, string(public), "a6_procurement_gate_version")
			})
		}
	}
}
