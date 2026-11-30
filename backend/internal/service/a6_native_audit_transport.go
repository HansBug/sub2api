package service

import (
	"context"
	"sync/atomic"
)

type a6AuditTransportKey struct{}

// The transport flips Attempted after the single-send guard permits a real
// round trip. The handler then copies only metering and disconnection state
// before returning to the audit middleware on the same goroutine.
type A6NativeAuditState struct {
	Attempted    atomic.Bool
	Usage        OpenAIUsage
	Disconnected bool
}

func WithA6NativeAuditTransport(ctx context.Context, state *A6NativeAuditState) context.Context {
	return context.WithValue(ctx, a6AuditTransportKey{}, state)
}

func observeA6NativeAuditTransport(ctx context.Context) {
	if state, _ := ctx.Value(a6AuditTransportKey{}).(*A6NativeAuditState); state != nil {
		state.Attempted.Store(true)
	}
}

// Upstream draining after a client disconnect can still produce metered usage.
func ObserveA6NativeAuditUsage(ctx context.Context, result *OpenAIForwardResult) {
	if result == nil {
		return
	}
	if state, _ := ctx.Value(a6AuditTransportKey{}).(*A6NativeAuditState); state != nil {
		state.Usage = result.Usage
		state.Disconnected = result.ClientDisconnect
	}
}

// ObserveA6NativeMessagesAuditUsage retains metering even when the client disconnects while the native upstream is still producing usage.
func ObserveA6NativeMessagesAuditUsage(ctx context.Context, result *ForwardResult) {
	if result == nil {
		return
	}
	if state, _ := ctx.Value(a6AuditTransportKey{}).(*A6NativeAuditState); state != nil {
		state.Usage = OpenAIUsage{InputTokens: result.Usage.InputTokens, OutputTokens: result.Usage.OutputTokens,
			CacheCreationInputTokens: result.Usage.CacheCreationInputTokens, CacheReadInputTokens: result.Usage.CacheReadInputTokens}
		state.Disconnected = result.ClientDisconnect
	}
}
