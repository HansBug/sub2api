# A6 account dispatch

The client calls Sub2API's authenticated `POST /v1/responses` with the public model ID. Each managed Sub2API account has one A6 inference key bound to one supplier, channel and listing. The gateway handles account selection, streaming, concurrency and usage. The separate control plane collects observations and publishes weights through the Sub2API admin API. [Control plane and operator UI](https://github.com/HansBug/a6-dispatch-console)

## Build and configure

Build the fork from its source checkout, then select that image in the upstream deployment of your choice.

```sh
docker build --build-arg VERSION=0.2.26 --build-arg COMMIT="$(git rev-parse --short HEAD)" -t sub2api:a6-dispatch .
```

For the upstream Compose deployment, the following service override selects the fork image and the two native IDs. Supply the IDs of the dedicated group and channel created in your instance. When the variables are omitted, this fork's gateway uses group 2 and channel 1. [Upstream deployment](../deploy/docker-compose.yml)

```yaml
services:
  sub2api:
    image: sub2api:a6-dispatch
    pull_policy: never
    environment:
      A6_NATIVE_GROUP_ID: "${A6_NATIVE_GROUP_ID:?set the native group ID}"
      A6_NATIVE_CHANNEL_ID: "${A6_NATIVE_CHANNEL_ID:?set the native channel ID}"
```

The managed OpenAI group allows one exact model. Its native channel belongs exclusively to that group and bills by upstream model. Each API-key account maps the model to itself and uses the A6 inference endpoint `https://api.a6api.vip/v1`. Keep provider keys in your instance's private configuration. `A6_NATIVE_AUDIT_DIR` enables per-request routing records when it points to a writable, persistent directory. [Group admission](../backend/internal/server/middleware/a6_account_route.go) · [Account requirements](../backend/internal/service/a6_account_route.go)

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

The isolated HTTP fixture exercises weighted first assignments, repeat turns, earlier stock cache entries, and ownership checks using two simulated providers. [Verification instructions](../tools/a6-affinity/README.md)
