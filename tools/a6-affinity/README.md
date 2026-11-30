# Responses session affinity

The test sends authenticated HTTP requests to Sub2API and identifies the selected account from the credential received by a local TLS supplier. It checks the response ID and the SHA-256 of the request body against each supplier receipt. The supplier implements JSON and SSE Responses and issues its own response and conversation IDs. All test identities, credentials, and prompts are synthetic.

## Compare the stock release and the managed group

| Case | Stock Sub2API 0.2.26 | Historical managed v4 | Compatible managed scheduler |
| --- | --- | --- | --- |
| Fixed session header or top-level string `prompt_cache_key` across changing prompts | Same account | Same account | Same account |
| No explicit ID, growing Responses history with stable first user message and prefix | Same account | A, B, A, B, A, B at equal weights | Same account |
| Existing stock session preference for eligible B, with new managed sessions allocated to A | Reads current and legacy stock keys | Chooses A | Adopts B |
| Existing stock content-hash preference for eligible B | Reads B | Chooses A | Adopts B |
| Owned response from A with a shared cache key independently associated with B | — | HTTP 409 | Resumes on A, preserves the independent cache preference for B |
| Same user's second downstream API key continuing a response issued for their first key | Allowed | HTTP 409 | HTTP 409 |

The stock and historical v4 columns record direct measurements on 2026-11-30. The compatible column gives the assertions for a fork build. The historical v4 executable had SHA-256 `a39bd1ea1f9850a8763fae84bdd7592b44d1bc1ab5200ce6327a85e89983f8d1`. The command prints the exact image and binary hashes, observed supplier selections, and per-run counts. These comparisons use the same model within each session and a fresh Redis database per gateway run.

## Accepted request forms

For this managed group, the ordinary entry point is `POST /v1/responses` with the authorized model and a downstream Bearer key. The test accesses the native HTTP listener directly. A proxy in front of that listener must pass the chosen header, including underscores when present.

1. The gateway takes the first nonempty header among `session-id`, `session_id`, `conversation_id`, `X-Session-Affinity`, `X-Session-Id`, `X-OpenCode-Session`, and `X-Conversation-ID`, in that order. Names are case-insensitive. A session value is an opaque string, trimmed at the edges, with a 1,024-byte limit. The same value can be reused across accepted forms. On the tested OpenAI API-key HTTP path, the supplier received the original `session_id` and `conversation_id` headers. The remaining five aliases were recognized by the scheduler.
2. With no explicit session header, a top-level string `prompt_cache_key` supplies the session identity. The provider received the original body bytes. For example, changing `input` each turn while keeping `"prompt_cache_key":"chat-example-42"` held the account. An application may reuse a cache key across separate conversations. An explicit session header gives each such conversation its own identity.
3. Stock `GenerateSessionHash` uses the request content when explicit IDs are absent. Its inputs include the model, tool/function definitions, instructions, leading system/developer messages, and the first user message. A string `input` contributes its full value. With an array, appending later turns to a stable opening history keeps the same hash. Changing the opening message or instructions can start a new binding. The compatible scheduler uses this hash as a preference. Independent prompts with different opening text still received the prescribed first-dispatch weights.
4. A returned `response.id` can be sent as top-level `previous_response_id`. A supplier-issued conversation can be resumed as `"conversation":"conv_…"` or `"conversation":{"id":"conv_…"}`. JSON and SSE completions both established usable bindings. A known response or conversation is verified for its group, model, user, and key. A conflicting explicit session owner, an unknown predecessor or conversation, and a predecessor from a different key produced HTTP 409 before the supplier saw a POST. A `msg_…` message ID supplied as a predecessor produced HTTP 400.

The fixture checks that body `session_id`, body `conversation_id`, `metadata.session_id`, a bare `conversation-id` header, and `X-Request-ID` supply no explicit session identity. A real supplier may validate extra body fields independently. Repeating a selected header, passing a non-string cache key with no explicit header, or exceeding the managed session-ID length limit produces HTTP 409. A request carrying `X-Codex-Turn-State` or `input[]` with an `item_reference` needs a known session or an owned response/conversation. The group’s restricted entry point handles HTTP JSON/SSE. Stock WebSocket, Chat Completions, and compact endpoints have their own handlers.

## Redis and availability

- The managed Redis pin is scoped to group, policy channel, downstream user, downstream API key, model, kind, and identifier. Its owner includes the native account and the supplier/channel/listing identity. An explicit session’s TTL measured 2,592,000 seconds and returned to that value when the session was used again. It survives an ordinary weight revision and depends on the binding remaining available in Redis.
- A content-derived preference in the compatible build uses the configured stock session TTL, which defaults to one hour. If its account becomes ineligible, a request carrying only full client-supplied history can take a healthy weighted replacement. Explicitly bound sessions and supplier-owned responses retain their stricter continuity rules.
- A healthy owner whose new-session share became zero kept its existing session. A healthy draining owner also completed its own previous response. Disabling that owner or applying a model cooldown produced HTTP 503 with zero supplier POSTs for the bound request. A fresh request went to the healthy peer. Restoring the original account allowed its explicit session to resume.
- Stock session keys have the form `sticky_session:<group>:openai:<hash>`. The current hash is 16 hexadecimal digits from xxHash64. The legacy SHA-256 format is read according to the upstream compatibility setting. Stock’s default active session TTL is 3,600 seconds. The compatible scheduler consults these group-level keys as preferences for eligible members. Strong scoped identities take precedence. A stock session preference by itself cannot authorize an unknown turn state, response, or conversation.
- Historical sidecar imports use a separate `a6:native:{<group>-<channel>}:legacy:` key family scoped by credential and model. Both managed versions resumed an imported binding. They could also resume a historical stock response after verifying the stored user, key, and account. The fixture exercises these two migrations separately.

Account affinity gives the supplier a chance to reuse a prompt/KV cache. Cache eligibility, the reusable token prefix, retention, and the supplier’s internal serving replicas determine the actual hit. This fixture measures account selection and request forwarding on the isolated network. A real cache-hit rate requires measurements from the inference supplier.

## Reproduce

Use Bash, OpenSSL, Python 3, Docker, and Docker Compose. Make the local gateway image and the digest-pinned PostgreSQL, Redis, and Python images in [compose.yaml](compose.yaml) available first. Each invocation starts a fresh four-service internal Docker network, publishes zero host ports, generates a test CA and ephemeral credentials, and removes its containers, network, and volumes on exit. The controls use upstream commit `9494105c7e350937a61bd78b3f913a5a10867f58`.

From the fork root, build a local image and run the compatible assertions. The optional second argument selects an image explicitly. By default the runner looks for one tagged local image whose OCI revision matches the checkout, then uses the `sub2api:affinity-local` tag if it finds none.

```bash
docker build -t sub2api:affinity-local .
tools/a6-affinity/run.sh compatible sub2api:affinity-local
tools/a6-affinity/run.sh stock
```

For a local reconstruction of the historical comparison, build the snapshot that predates the compatibility change.

```bash
git worktree add --detach ../sub2api-affinity-v4 61423567f1c2fe457df0f2e5c1aae0a1e63ce0c2
docker build -t sub2api:affinity-v4-rebuild ../sub2api-affinity-v4
tools/a6-affinity/run.sh v4-rebuild sub2api:affinity-v4-rebuild
```

The strict `v4` mode accepts the archived release image. The stock and strict historical modes check the immutable image identity, and strict historical mode also checks the executable hash. `v4-rebuild` runs the historical behavior assertions against a locally rebuilt image. `EXPECTED_IMAGE_ID` can pin a compatible or rebuilt image. The runner reads the upstream hostname restriction from the checked-out fork and resolves that name to the isolated mock. Set `SUB2API_SOURCE` to the fork root when running the fixture from another directory. An optional third argument supplies the mock’s DNS alias when testing a different hostname restriction. Standard output is the JSON report. Standard error contains Compose progress.
