# A6 account dispatch

The client calls Sub2API with its downstream key and the public model ID. Each managed Sub2API account has one A6 inference key bound to one supplier, channel and listing. The gateway handles account selection, streaming, concurrency and usage. The control plane calculates shares even while downstream access is closed and publishes them through the Sub2API admin API when an operator opens a model. [Control plane and operator UI](https://github.com/HansBug/a6-dispatch-console)

| Protocol in the native channel | Group platform | Downstream endpoint |
| --- | --- | --- |
| `responses` | OpenAI | `POST /v1/responses` |
| `chat_completions` | OpenAI | `POST /v1/chat/completions` |
| `messages` | Anthropic | `POST /v1/messages` |

Each registered group has an exact-model entitlement and a dedicated channel. The operator's controller marks its group with `a6-procurement:v1` in the group description and commits the same protocol at the channel, model and account. It publishes the model's availability in `features_config.a6_dispatch.models[model].enabled`. Closing stops new requests and later continuation requests. A stream already forwarded can finish. Group and channel IDs come from the native instance and can differ for every model.

The protected `GET /api/v1/admin/groups/{id}` response includes `a6_procurement_gate_version: 1`. The running binary supplies this value for both ordinary and registered groups. A controller can check it before purchasing a credential or changing an account. In a deployment with multiple gateway replicas, upgrade each serving replica before enabling publication.

## Build and configure

Build the fork from its source checkout, then select that image in the upstream deployment of your choice.

```sh
docker build --build-arg VERSION=0.2.26 --build-arg COMMIT="$(git rev-parse --short HEAD)" -t sub2api:a6-dispatch .
```

For an existing single-group Responses deployment, the original two native IDs continue to identify its pool while its controller is upgraded. Their defaults are group 2 and channel 1. Newly registered groups are discovered through their native admin configuration. The following Compose override illustrates the compatibility settings. [Upstream deployment](../deploy/docker-compose.yml)

```yaml
services:
  sub2api:
    image: sub2api:a6-dispatch
    pull_policy: never
    environment:
      A6_NATIVE_GROUP_ID: "${A6_NATIVE_GROUP_ID:?set the native group ID}"
      A6_NATIVE_CHANNEL_ID: "${A6_NATIVE_CHANNEL_ID:?set the native channel ID}"
```

The native channel belongs exclusively to its registered group and bills by upstream model. Each API-key account maps the model to itself and uses the protocol's A6 inference endpoint. Keep provider keys in the instance's private configuration. `A6_NATIVE_AUDIT_DIR` enables per-request routing records when it points to a writable, persistent directory. [Group admission](../backend/internal/server/middleware/a6_account_route.go) · [Account requirements](../backend/internal/service/a6_account_route.go)

## What makes a percentage effective

1. The controller stages each account's `extra.a6_dispatch` through `POST /api/v1/admin/accounts/bulk-update`. The record contains the model, policy revision, share, role and state. A share of `0.35` means 35% of new independent assignments in the normal plan.
2. `PUT /api/v1/admin/channels/{id}` commits `features_config.a6_dispatch.models[model]`. Its `members` map uses native account IDs as keys. Accounts are checked against the committed revision and binding before use. `GET /api/v1/admin/channels/{id}` returns the active configuration.
3. The gateway applies smooth weighted round-robin in Redis to new assignments. An existing session uses its bound native account. A supplier failure can change the shares seen by new sessions. [Channel and account validation](../backend/internal/service/a6_native_plan.go) · [Native selection](../backend/internal/service/a6_native_scheduler.go)

The `a6-dispatch-v4-deployed` tag identifies the original v4 gateway source before the session-affinity compatibility update. The fork's default branch is `a6-dispatch-v4`.

## Session affinity on the Responses endpoint

The weights act on the first assignment. On subsequent turns, Sub2API keeps an eligible account for the session even when a new allocation is published or that account is draining. The gateway records `new` or `affinity` with the actual native account ID in its routing audit.

| What the client sends | How the gateway chooses an account |
| --- | --- |
| A supported session header, for example `session_id`, or a `prompt_cache_key` | Reuse the established assignment. The first request can adopt an eligible account already in the stock sticky cache. |
| Full conversation history with no session ID | Reuse Sub2API's own hash of the original request. Appending turns preserves the hash when the model, instructions, tools, opening system/developer messages and first user content stay the same. An eligible stock binding can be adopted across upgrades. If an account becomes unavailable, a content-only request can take a healthy replacement. |
| An owned `previous_response_id` or supplier-issued `conversation` | Return to the account that owns the continuation. An unrelated prompt cache key cannot redirect it. Unknown or conflicting continuations return HTTP 409. If the bound account cannot serve the stateful request, the gateway returns HTTP 503. |

The content-based binding follows `gateway.openai_ws.sticky_session_ttl_seconds` and refreshes on use. Native explicit-session and response bindings use a 30-day sliding window. Clients that resend only the latest message can supply a stable session ID to distinguish their conversation. Different conversations with an identical opening and routing context can otherwise share a content-derived affinity. An account assignment keeps upstream prompt-cache reuse possible. Cache hits and cached input tokens remain measurements from the provider.

The three-protocol fixture verifies the selected supplier from its TLS receipt, checks the buyer's native usage and debit, and exercises close, reopen and an upstream failure. A separate Responses fixture checks earlier stock cache entries, session recovery and ownership. Both run against a gateway image on an isolated Docker network. [Three-protocol fixture](../tools/a6-protocols/README.md) · [Responses affinity fixture](../tools/a6-affinity/README.md)
