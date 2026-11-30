package handler

import (
	"context"
	"errors"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// Discover the registration using the gateway's native channel/account repositories.
// Anthropic model listings use the same admission gates as the Messages handler.
func (h *GatewayHandler) A6NativeRegistration(ctx context.Context, group *service.Group, legacyChannelID int64, listing bool) (service.A6NativeRegistration, error) {
	if h == nil || h.openAIGatewayService == nil {
		return service.A6NativeRegistration{}, errors.New("native account scheduling is unavailable")
	}
	var prepareMessages func(context.Context, *service.Group) (context.Context, error)
	if h.gatewayService != nil {
		prepareMessages = h.gatewayService.WithA6MessagesScheduling
	}
	return h.openAIGatewayService.A6NativeRegistration(ctx, group, legacyChannelID, listing, prepareMessages)
}
