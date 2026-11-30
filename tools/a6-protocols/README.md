# Multi-protocol gateway acceptance test

This fixture runs Sub2API, PostgreSQL, Redis, and a TLS supplier on a fresh internal Docker network. It publishes zero host ports. A native administrator creates each group, channel, supplier account, user, key, and policy through HTTP. Every supplier credential, buyer identity, and prompt belongs to that test run. The group for the legacy Responses scheduler uses the original compatibility configuration.

## Run

Use Bash, OpenSSL, Python 3, Docker, and Docker Compose. Load the gateway image and the digest-pinned infrastructure images from the Compose files locally. From the fork root, run either mode with a local image reference.

```bash
tools/a6-protocols/run.sh baseline "$PRE_MULTI_PROTOCOL_IMAGE" >baseline.json
tools/a6-protocols/run.sh candidate "$MULTI_PROTOCOL_IMAGE" >candidate.json
```

`baseline` reproduces the old fixed group's HTTP 404 for Chat and Messages. It also checks that a new group marked closed still accepts a Responses request on the old image, exposes the model, and charges the customer once.

When the console checkout contains its native publication test, select the real publisher as the fixture driver. It receives a fresh gateway, the same supplier and read-only mounts of its controller code and test. It uses the same audit and payment reconciliation.

```bash
A6_CONSOLE_CHECKOUT="$CONSOLE_CHECKOUT" tools/a6-protocols/run.sh publisher "$MULTI_PROTOCOL_IMAGE" >publisher.json
A6_CONSOLE_CHECKOUT="$CONSOLE_CHECKOUT" tools/a6-protocols/run.sh publisher-baseline "$PRE_MULTI_PROTOCOL_IMAGE" >publisher-baseline.json
```

The publisher baseline checks that the controller declines to expose products on an incompatible gateway. The report requires zero inference requests, supplier POSTs, native audit rows, usage rows, and billing deductions. The positive publisher run requires a paid request for each of the three published models.

The administrator's single-group GET reports the runtime capability. Positive tests require integer `a6_procurement_gate_version=1` on an ordinary group and a registered group. Historical images omit the field.

`candidate` requires the new scope registration and protocol-specific handlers. It runs the three managed products together with the historical Astra group and ordinary native groups for all three protocols. Both modes compare ordinary JSON and SSE responses with the supplier, including the stock Anthropic supplier query. It checks the following behavior.

- Eight independent first turns per protocol alternate JSON and SSE. An additional round interleaves all three products. The supplier identifies each purchase from the credential received on the original endpoint. The fixture uses different weights for Responses, Chat Completions, and Messages.
- The response body or SSE event sequence matches the supplier's protocol, model, issued response ID, content, and usage. The supplier compares the original request path and model. The buyer probe compares the JSON sent over TLS, including tool definitions, and records both request body hashes.
- Four simultaneous first turns share one owner. An explicit session and a growing conversation retain their owner across a weight change. A second key can start the same session or opening history independently. Responses also checks a supplier-issued predecessor and cross-key rejection.
- A disabled supplier blocks its bound session. Fresh sessions select the healthy peer. Re-enabling the supplier restores its own session.
- Policy changes take effect while the original gateway process stays up. Attached accounts await their first published policy. A closed product disappears for its buyer's key and returns HTTP 503 for both fresh and bound requests. Other products continue serving. Reopening restores the original model.
- The fixture exercises native group entitlement, key quota after a real local deduction, an empty buyer balance, and a supplier HTTP 503. Each attempted inference produces one TLS purchase. Local rejections produce zero.
- PostgreSQL usage rows and billing deduplication records join to the response's server-issued `X-Client-Request-ID`. The test compares supplier, listing, account, group, model, plan revision, endpoint, HTTP outcome and token counts with native audit and checks the buyer's final balance against actual charges. Published fixture token prices let it compute each expected amount independently.

The JSON report contains the image ID, executable SHA-256, scoped scenario results, net customer debit, billing and audit counts, and per-request receipts. Each run removes its own containers, volumes, network, and ephemeral test certificates on exit. Use `EXPECTED_IMAGE_ID=sha256:...` to pin the image. The runner obtains the supported supplier hostname from the checkout and resolves it inside Docker to the fixture. When testing an image built with a different hostname, pass its expected DNS name as the third argument.

The [Responses affinity fixture](../a6-affinity/README.md) covers additional historical session aliases, migration and concurrency cases.
