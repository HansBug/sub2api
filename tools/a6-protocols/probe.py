"""Send real authenticated gateway requests and compare them with the TLS supplier's receipts."""

import collections
import datetime as dt
import json
import os
import sys
import threading
import time
from concurrent.futures import ThreadPoolExecutor

from catalog import CHAT, LEGACY, MESSAGES, PLAIN, PLAIN_CHAT, PLAIN_MESSAGES, PRODUCTS, RESPONSES
from gateway import Admin, Scope, check, exchange, records


def request_body(product, text, stream=False):
    body = {"model": product.model, "stream": stream}
    if product.protocol == "responses":
        return {**body, "input": text}
    body["messages"] = [{"role": "user", "content": text}]
    if product.protocol == "messages":
        body["max_tokens"] = 128
    elif stream:
        body["stream_options"] = {"include_usage": True}
    return body


def auth(product, token):
    if product.protocol == "messages":
        return {"x-api-key": token, "anthropic-version": "2023-06-01"}
    return {"Authorization": "Bearer " + token}


def difference(expected, actual, path="$"):
    if isinstance(actual, dict) and isinstance(expected, dict):
        changed = []
        for key in sorted(expected.keys() | actual.keys()):
            if key not in actual or key not in expected:
                changed.append(f"{path}.{key} {'added' if key in actual else 'missing'}")
            else:
                changed.extend(difference(expected[key], actual[key], f"{path}.{key}"))
        return changed
    if isinstance(expected, list) and isinstance(actual, list) and len(expected) == len(actual):
        return [issue for idx, (x, y) in enumerate(zip(expected, actual)) for issue in difference(x, y, f"{path}[{idx}]")]
    return [] if expected == actual else [f"{path}: {str(actual)[:70]} vs {str(expected)[:70]}"]


class Probe:
    def __init__(self, mode, products=PRODUCTS):
        self.mode = mode
        self.admin = Admin()
        self.scopes = {p: Scope(self.admin, p) for p in products}
        self.buyer = self.admin.user("buyer", self.scopes.values()) if self.scopes else None
        self.keys = {p: self.admin.key(self.buyer, scope) for p, scope in self.scopes.items()}
        self.requests = []
        self.results = {}
        self.failures = {}

    def post(self, product, *, path=None, body=None, key=None, headers=None, status=200, posts=None, strict=True):
        path = path or product.path
        body = body or request_body(product, f"independent local prompt {len(self.requests) + 1}")
        key = key or self.keys[product]
        all_headers = {**auth(product, key["key"]), **(headers or {})}
        before = len(records())
        reply = exchange("POST", path, body, headers=all_headers)
        return self.accept(product, path, body, key, reply, records()[before:], status, posts, strict)

    def accept(self, product, path, body, key, reply, additions, status, posts=None, strict=True):
        scope = self.scopes[product]
        index = len(self.requests) + 1
        actual, result, rid, media, digest = reply
        success = actual == 200
        row = {"rid": rid, "model": body["model"], "scope": product.model, "path": path,
               "group": scope.group, "channel": scope.channel, "key": key.get("id"), "status": actual,
               "stream": body.get("stream", False), "revision": getattr(scope, "revision", ""),
               "posts": len(additions), "body_exact": False}
        if additions:
            row["upstream_attempts"] = [
                {k: receipt[k] for k in ("serial", "sid", "model", "path", "status", "body_sha256")}
                for receipt in additions
            ]
        if len(additions) == 1:
            receipt = additions[0]
            sid = receipt["sid"]
            row.update(sid=sid, account=scope.accounts.get(sid), supplier_status=receipt["status"],
                       body_exact=receipt["body_sha256"] == digest, request_sha256=digest,
                       upstream_sha256=receipt["body_sha256"], receipt_number=receipt["serial"])
        self.requests.append(row)
        expected = (status,) if isinstance(status, int) else status
        error = result.get("error", {}) if isinstance(result, dict) else {}
        check(actual in expected, f"{product.protocol} #{index} {path}: HTTP {actual}, expected {expected}; "
              f"{str(error)[:260]}")
        expected_count = int(success) if posts is None else posts
        check(len(additions) == expected_count,
              f"{product.protocol} #{index} HTTP {actual}: {len(additions)} upstream POSTs, expected {expected_count}")
        if not success or not strict:
            return row
        check(receipt["valid"] and receipt["status"] == 200 and receipt["path"] == product.supplier_path and
              receipt["model"] == body["model"] and sid in scope.accounts, f"upstream identity/path/model #{index}")
        check(receipt["body"] == body, f"upstream JSON #{index} changed fields: "
              f"{[k for k in (body.keys() | receipt['body'].keys()) if body.get(k) != receipt['body'].get(k)]}")
        supplier_result = receipt["result"]
        if row["stream"]:
            check(media == "text/event-stream", f"expected SSE #{index}")
            if product.protocol == "responses":
                result = [frame for frame in result if frame[1] != "[DONE]"]
            check(result == receipt["frames"], f"{product.protocol} #{index} SSE: {difference(receipt['frames'], result)[:8]}")
        else:
            check(media == "application/json" and result == supplier_result,
                  f"{product.protocol} #{index} {media} JSON: {difference(supplier_result, result)[:8]}")
        row["response_id"] = supplier_result["id"]
        return row

    def models(self, product):
        status, value, *_ = exchange("GET", "/v1/models", headers=auth(product, self.keys[product]["key"]))
        check(status == 200 and isinstance(value.get("data"), list), f"GET models for {product.model}: HTTP {status}")
        items = value["data"]
        ids = [model["id"] for model in items]
        if self.mode != "baseline" and product.managed:
            check(all(item.get("owned_by") == product.platform for item in items), "model listing owner")
            if product.protocol == "messages":
                check(value.get("has_more") is False and value["first_id"] == (ids[0] if ids else None) and
                      value["last_id"] == (ids[-1] if ids else None) and
                      all(item["type"] == "model" and item["display_name"] == item["id"] for item in items),
                      "native Anthropic model listing")
        return ids

    def baseline(self):
        legacy = self.scopes[LEGACY]
        legacy.policy(1)
        self.post(LEGACY)
        denied = []
        for wrong in [CHAT, MESSAGES]:
            result = self.post(LEGACY, path=wrong.path, body=request_body(wrong, "unsupported legacy protocol"), status=404)
            denied.append(result["status"])
        # This ordinary group has the future ownership marker and a disabled policy. The old
        # gateway still selects an account and charges for an inference on the native Responses path.
        scope = self.scopes[RESPONSES]
        scope.policy(enabled=False)
        result = self.post(RESPONSES, strict=False)
        check(result["posts"] == 1 and result["supplier_status"] == 200 and RESPONSES.model in self.models(RESPONSES),
              "historical image did not reproduce unrestricted dynamic scope")
        self.results["legacy_behavior"] = {"fixed_group_chat_and_messages_http": denied,
                                          "closed_dynamic_group_http": result["status"],
                                          "closed_dynamic_group_tls_posts": result["posts"],
                                          "closed_dynamic_models_list_includes_product": True}
        self.results["ordinary_native_protocols"] = self.ordinary()

    def ordinary(self):
        outcomes = {}
        for product in (PLAIN, PLAIN_CHAT, PLAIN_MESSAGES):
            rows = [self.post(product, body=request_body(product, f"unmanaged {product.protocol} {stream}", stream=stream))
                    for stream in (False, True)]
            outcomes[product.protocol] = {"http": [row["status"] for row in rows], "supplier_path": product.supplier_path,
                                          "wire_body_unchanged": all(row["body_exact"] for row in rows)}
        return outcomes

    def unpublished(self):
        return {product.model: self.post(product, status=503)["status"] for product in (RESPONSES, CHAT, MESSAGES)}

    def weighted(self, product, share, rounds=8):
        scope = self.scopes[product]
        scope.policy(share)
        check(self.models(product) == [product.model], f"dedicated /models for {product.model}")
        chosen = []
        for i in range(rounds):
            result = self.post(product, body=request_body(product, f"new {product.model} buyer session {i}", stream=i % 2 == 1))
            chosen.append(result["sid"])
        counts = collections.Counter(chosen)
        a, b = product.supplier_ids
        check(counts[a] == int(share * rounds) and counts[b] == int((1 - share) * rounds),
              f"cold dispatch for {product.model}: {dict(counts)} at share {share}")
        return {"cold_dispatch_suppliers": chosen, "first_supplier_share": share,
                "json_responses": rounds // 2, "sse_responses": rounds // 2}

    def interleaved(self):
        products = (RESPONSES, CHAT, MESSAGES)
        weights = (0.75, 0.25, 0.5)
        for product, share in zip(products, weights):
            self.scopes[product].policy(share)
        owners = {p: [] for p in products}
        for turn in range(4):
            for offset in range(len(products)):
                product = products[(turn + offset) % len(products)]
                row = self.post(product, body=request_body(product, f"interleaved cold turn {turn}", stream=bool(turn % 2)))
                owners[product].append(row["sid"])
        for product, share in zip(products, weights):
            a, b = product.supplier_ids
            check(owners[product].count(a) == 4 * share and owners[product].count(b) == 4 * (1 - share),
                  f"interleaved per-model weights {product.model}: {owners[product]}")
        return {p.model: owners[p] for p in products}

    def concurrent_first(self, product):
        self.scopes[product].policy(0.5)
        key = self.keys[product]
        heads = {**auth(product, key["key"]), "X-Session-Id": "simultaneous initial explicit turns"}
        bodies = [request_body(product, f"parallel local turn {i}") for i in range(4)]
        barrier = threading.Barrier(len(bodies), timeout=10)
        def send(body):
            barrier.wait()
            return exchange("POST", product.path, body, headers=heads)
        before = len(records())
        with ThreadPoolExecutor(max_workers=len(bodies)) as pool:
            replies = list(pool.map(send, bodies))
        receipts = records()[before:]
        owners, issues = [], []
        for body, reply in zip(bodies, replies):
            matches = [receipt for receipt in receipts if receipt["body"] == body]
            try:
                row = self.accept(product, product.path, body, key, reply, matches, 200)
                owners.append(row["sid"])
            except AssertionError as exc:
                issues.append(str(exc))
        check(not issues and len(owners) == len(receipts) == len(bodies) and len(set(owners)) == 1,
              f"simultaneous first turns for {product.model}: owners {owners}, {len(receipts)} TLS POSTs, {issues}")
        return {"requests": len(bodies), "supplier_posts": len(receipts), "owners": owners}

    def affinity(self, product):
        scope = self.scopes[product]
        a, b = product.supplier_ids
        scope.policy(1)
        session = {"X-Session-Id": "same opaque session across models and keys"}
        first = self.post(product, headers=session)
        check(first["sid"] == a, "initial explicit owner")
        def history(followup=None):
            opening = [{"role": "user", "content": "stable first turn with local history"}]
            if followup:
                opening += [{"role": "assistant", "content": "old reply"}, {"role": "user", "content": followup}]
            body = request_body(product, "unused")
            body["input" if product.protocol == "responses" else "messages"] = opening
            return body
        check(self.post(product, body=history())["sid"] == a, "initial content owner")
        scope.policy(0)
        check(self.post(product, headers=session)["sid"] == a, "explicit session must survive zero new share")
        check(self.post(product, body=history("new turn"))["sid"] == a, "growing conversation keeps first owner")
        other_key = self.admin.key(self.buyer, scope)
        check(self.post(product, key=other_key, headers=session)["sid"] == b, "second key must make an independent allocation")
        check(self.post(product, key=other_key, body=history("new turn for a second key"))["sid"] == b,
              "second key must make an independent allocation for the same opening history")
        check(self.post(product)["sid"] == b, "new session follows new weights")
        if product.protocol == "responses":
            prior = {**request_body(product, "resume actual supplier response"), "previous_response_id": first["response_id"]}
            check(self.post(product, body=prior)["sid"] == a, "supplier continuation on first owner")
            self.post(product, key=other_key, body=prior, status=409)
        scope.policy(0.5)
        scope.account(a, status="inactive")
        self.post(product, headers=session, status=503)
        for _ in range(3):
            check(self.post(product)["sid"] == b, "healthy peer takes fresh requests")
        scope.account(a, status="active")
        check(self.post(product, headers=session)["sid"] == a, "restored explicit owner")
        return {"first_owner": a, "retained_across_weight_change": a, "content_history_owner": a,
                "second_key_owner": b, "second_key_content_owner": b, "disabled_owner_http": 503,
                "fresh_during_failure": b}

    def native_payload(self, product):
        schema = {"type": "object", "properties": {"city": {"type": "string"}}, "required": ["city"]}
        body = request_body(product, "Tell me about local weather.")
        if product.protocol == "responses":
            body.update(instructions="Prefer the supplied tool.", tools=[{
                "type": "function", "name": "weather", "description": "local option", "parameters": schema}])
        elif product.protocol == "chat_completions":
            body.update(temperature=0.25, tools=[{"type": "function", "function": {
                "name": "weather", "description": "local option", "parameters": schema}}])
        else:
            body.update(system=[{"type": "text", "text": "Prefer the supplied tool.",
                                 "cache_control": {"type": "ephemeral"}}],
                        tools=[{"name": "weather", "description": "local option", "input_schema": schema}])
        row = self.post(product, body=body)
        return {"tool_schema_preserved": True, "exact_wire_body": row["body_exact"]}

    def limits(self, product):
        scope = self.scopes[product]
        limited = self.admin.key(self.buyer, scope, quota=0.000001)
        self.post(product, key=limited)
        for _ in range(60):
            state = self.admin.api("GET", f"/keys/{limited['id']}", token=self.buyer)
            if state["quota_used"] >= state["quota"]:
                break
            time.sleep(0.1)
        check(state["quota_used"] >= state["quota"] > 0, "native key usage reached quota")
        blocked = self.post(product, key=limited, status=(403, 429))
        bad = self.post(product, key={"key": "synthetic-invalid-downstream-key"}, status=401)
        other = CHAT if product != CHAT else RESPONSES
        wrong = {**request_body(product, "wrong model entitlement"), "model": other.model}
        denied = self.post(product, body=wrong, status=(400, 403, 404))
        other_path = self.post(product, path=other.path, status=404)
        return {"exhausted_key_http": blocked["status"], "invalid_key_http": bad["status"],
                "wrong_model_http": denied["status"], "wrong_endpoint_http": other_path["status"]}

    def entitlement(self):
        ordinary_only = self.admin.user("ordinary-only", [self.scopes[PLAIN]])
        denied = []
        for product in (RESPONSES, CHAT, MESSAGES):
            status, *_ = exchange("POST", "/api/v1/keys", {"name": "unauthorized test",
                                  "group_id": self.scopes[product].group}, ordinary_only)
            check(status == 403, f"ordinary buyer cannot issue a {product.model} key: got HTTP {status}")
            denied.append(status)
        no_balance = self.admin.user("empty-balance", [self.scopes[MESSAGES]], balance=0)
        key = self.admin.key(no_balance, self.scopes[MESSAGES])
        blocked = self.post(MESSAGES, key=key, status=(402, 403, 429))
        return {"ineligible_key_creation_http": denied, "zero_balance_http": blocked["status"]}

    def toggle(self, product):
        scope = self.scopes[product]
        pinned = {"X-Session-Id": "same opaque session across models and keys"}
        scope.policy(enabled=False)
        check(self.models(product) == [], f"disabled product still present in /models for {product.model}")
        self.post(product, status=503)
        self.post(product, headers=pinned, status=503)
        check(self.post(LEGACY)["sid"] in LEGACY.supplier_ids, "legacy product while another product is disabled")
        self.post(PLAIN)
        other = CHAT if product == MESSAGES else MESSAGES
        self.post(other)
        scope.policy(1)
        check(self.models(product) == [product.model], "re-enabled product listing")
        self.post(product)
        return {"closed_fresh_http": 503, "closed_bound_http": 503, "closed_models": [],
                "other_managed_model_http": 200, "legacy_http": 200, "ordinary_native_http": 200, "reopened_http": 200}

    def upstream_failure(self, product):
        result = self.post(product, body=request_body(product, "fixture-supplier-error"), status=range(500, 600), posts=1)
        check(result["supplier_status"] == 503, "supplier must inject one failure")
        return {"http": result["status"], "tls_posts": result["posts"]}

    def case(self, name, function, *args):
        try:
            self.results[name] = function(*args)
        except (AssertionError, KeyError, TypeError, ValueError) as exc:
            self.failures[name] = str(exc)
            print(f"{name}: {exc}", file=sys.stderr, flush=True)

    def candidate(self):
        self.scopes[LEGACY].policy(0.5)
        self.post(LEGACY)
        self.case("ordinary_native_protocols", self.ordinary)
        self.case("new_accounts_before_first_commit", self.unpublished)
        for product, share in [(RESPONSES, 0.75), (CHAT, 0.25), (MESSAGES, 0.5)]:
            self.case(product.protocol + "_weights", self.weighted, product, share)
        self.case("interleaved_cold_sessions", self.interleaved)
        for product in (RESPONSES, CHAT, MESSAGES):
            for operation in [self.native_payload, self.concurrent_first, self.affinity, self.limits, self.toggle]:
                self.case(product.protocol + "_" + operation.__name__, operation, product)
        self.case("native_group_permissions", self.entitlement)
        for product in (RESPONSES, CHAT, MESSAGES):
            self.case(product.protocol + "_upstream_failure", self.upstream_failure, product)

    def gate_version(self):
        # The throwaway gateway bootstraps one ordinary group before any fixture publication.
        groups = {"ordinary": self.scopes[PLAIN].group if PLAIN in self.scopes else 1}
        if RESPONSES in self.scopes:
            groups["managed"] = self.scopes[RESPONSES].group
        versions = {}
        for kind, group_id in groups.items():
            group = self.admin.manage("GET", f"/groups/{group_id}")
            check((group.get("description") == "a6-procurement:v1") == (kind == "managed"),
                  f"native {kind} group fixture")
            version = group.get("a6_procurement_gate_version")
            if self.mode in ("baseline", "publisher-baseline"):
                check("a6_procurement_gate_version" not in group, "old image unexpectedly advertises the native gate")
            else:
                check(type(version) is int and version == 1, f"{kind} group GET returned native gate version {version!r}")
            versions[kind] = version
        return versions

    def report(self):
        self.case("native_admin_procurement_gate_version", self.gate_version)
        check(sum(r["posts"] for r in self.requests) == len(records()), "all TLS attempts counted")
        return {"mode": self.mode, "image_id": os.environ["FIXTURE_IMAGE_ID"],
                "binary_sha256": os.environ["FIXTURE_BINARY_SHA256"],
                "tested_at": dt.datetime.now(dt.timezone.utc).isoformat(), "requests": self.requests,
                "initial_balances": self.admin.users, "scenarios": self.results, "failures": self.failures}


if __name__ == "__main__":
    mode = sys.argv[1]
    probe = Probe(mode)
    if mode == "baseline":
        probe.baseline()
    else:
        probe.candidate()
    print(json.dumps(probe.report()))
