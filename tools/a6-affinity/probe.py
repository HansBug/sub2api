"""Exercise the authenticated HTTP gateway and check the actual TLS supplier receipts."""

import ctypes
import datetime as dt
import hashlib
import http.client
import json
import os
import socket
import sys
import threading
from concurrent.futures import ThreadPoolExecutor
from urllib.request import urlopen

from provider import HEADERS, NAMES, credential

MODEL = "gpt-4.1"
GROUP, CHANNEL = 2, 1
# Synthetic identifiers need only be stable within this two-account fixture.
SUPPLIER = {"A": 11, "B": 22}


def stamp(moment):
    return moment.isoformat(timespec="seconds").replace("+00:00", "Z")


def check(condition, message):
    if not condition:
        raise AssertionError(message)


def exchange(method, path, body=None, token=None, headers=()):
    data = json.dumps(body, separators=(",", ":"), ensure_ascii=False).encode() if body is not None else b""
    conn = http.client.HTTPConnection("127.0.0.1", 8080, timeout=25)
    try:
        conn.putrequest(method, path)
        if token:
            conn.putheader("Authorization", "Bearer " + token)
        if data:
            conn.putheader("Content-Type", "application/json")
            conn.putheader("Content-Length", str(len(data)))
        for name, value in headers:
            conn.putheader(name, value)
        conn.endheaders(data)
        response = conn.getresponse()
        raw = response.read()
        if "text/event-stream" in response.getheader("Content-Type", ""):
            events = [json.loads(x[5:]) for x in raw.splitlines() if x.startswith(b"data:") and b"[DONE]" not in x]
            completed = [e["response"] for e in events if e.get("type") == "response.completed"]
            check(len(completed) == 1, "expected a completed SSE response")
            obj = completed[0]
        else:
            obj = json.loads(raw)
        return response.status, obj, hashlib.sha256(data).hexdigest()
    finally:
        conn.close()


def management(method, path, body=None, token=None):
    status, obj, _ = exchange(method, "/api/v1" + path, body, token)
    check(status < 300 and obj.get("code") == 0, f"fixture management {method} {path}: {status}, {obj.get('reason', '')}")
    return obj["data"]


def redis(*args):
    """Only accesses the throwaway fixture's Redis, using the subset of RESP2 needed here."""
    parsed = [str(x).encode() for x in args]
    packet = f"*{len(parsed)}\r\n".encode()
    for arg in parsed:
        packet += f"${len(arg)}\r\n".encode() + arg + b"\r\n"
    with socket.create_connection(("cache", 6379), timeout=5) as conn, conn.makefile("rb") as reader:
        conn.sendall(packet)
        head = reader.readline().rstrip(b"\r\n")
        if head.startswith(b":"):
            return int(head[1:])
        if head.startswith(b"+"):
            return head[1:].decode()
        check(head.startswith(b"$"), f"unexpected fixture Redis reply: {head!r}")
        size = int(head[1:])
        return reader.read(size).decode() if size >= 0 else None


def xxh64(value):
    library = ctypes.CDLL("libxxhash.so.0")
    library.XXH64.argtypes = (ctypes.c_void_p, ctypes.c_size_t, ctypes.c_uint64)
    library.XXH64.restype = ctypes.c_uint64
    encoded = value.encode()
    return f"{library.XXH64(encoded, len(encoded), 0):016x}"


def stock_key(value, scheme):
    h = xxh64(value) if scheme == "xxhash64" else hashlib.sha256(value.encode()).hexdigest()
    return f"sticky_session:{GROUP}:openai:{h}"


def array_digest(*parts):
    return hashlib.sha256(json.dumps(parts, separators=(",", ":")).encode()).hexdigest()


def native_key(uid, kid, kind, value):
    digest = array_digest(str(uid), str(kid), MODEL, kind, value)
    return f"a6:native:{{{GROUP}-{CHANNEL}}}:pin:{digest}"


def records():
    with urlopen("http://supplier:8088/records", timeout=5) as resp:
        return json.load(resp)


class Gateway:
    def __init__(self):
        self.host = os.environ["FIXTURE_DNS"]
        check(socket.gethostbyname("supplier") == socket.gethostbyname(self.host), "TLS alias must point to fixture")
        self.password = os.environ["FIXTURE_PASSWORD"]
        self.admin = self.login("admin@fixture.invalid")
        self.seq = 0
        self.post_count = self.rejections = 0
        self.accounts = {}
        self.extras = {}
        group = self.manage("POST", "/groups", {"name": "Fixture group", "platform": "openai",
                            "is_exclusive": True, "rate_multiplier": 1, "subscription_type": "standard",
                            "model_allowlist": {"enabled": True, "models": [MODEL]}})
        check(group["id"] == GROUP, "fixture group ID")
        channel = self.manage("POST", "/channels", {"name": "Fixture", "group_ids": [GROUP],
                              "billing_model_source": "upstream", "restrict_models": False, "model_mapping": {},
                              "features_config": {"a6_dispatch": {"version": 1, "models": {}}}})
        check(channel["id"] == CHANNEL, "fixture channel ID")
        for name in NAMES:
            sid = SUPPLIER[name]
            identity = {"supplier_id": sid, "channel_id": sid + 100, "listing_id": sid + 200}
            self.extras[name] = {
                "a6_pool": {"model": MODEL, "version": 1, **identity},
                "openai_responses_mode": "force_responses", "openai_passthrough": False, "openai_ws_force_http": True,
                "a6_dispatch": {"model": MODEL, "state": "managed_pending", "role": "standby",
                                "domain": str(sid), "share": 0}, "a6_dispatch_pending": True}
            account = self.manage("POST", "/accounts", {"name": f"A6 S{sid}", "platform": "openai", "type": "apikey",
                                  "credentials": {"api_key": credential(name), "base_url": f"https://{self.host}/v1",
                                                  "model_mapping": {MODEL: MODEL}}, "extra": self.extras[name],
                                  "group_ids": [GROUP], "concurrency": 4, "priority": 50})
            self.accounts[name] = account["id"]
        self.uid, self.key, self.token = self.user("first")
        self.kid = self.key["id"]

    def login(self, email):
        return management("POST", "/auth/login", {"email": email, "password": self.password})["access_token"]

    def manage(self, method, path, body=None):
        return management(method, "/admin" + path, body, self.admin)

    def mint(self, token):
        return management("POST", "/keys", {"name": "fixture", "group_id": GROUP}, token)

    def user(self, name):
        email = name + "@fixture.invalid"
        user = self.manage("POST", "/users", {"email": email, "password": self.password, "role": "user",
                           "balance": 1000, "concurrency": 8, "allowed_groups": [GROUP]})
        token = self.login(email)
        return user["id"], self.mint(token), token

    def update(self, name, **fields):
        self.manage("PUT", f"/accounts/{self.accounts[name]}", fields)

    def policy(self, share_a, *, draining=None):
        self.seq += 1
        revision = f"{self.seq:016x}"
        now = dt.datetime.now(dt.timezone.utc)
        members = {}
        failovers = {}
        for name, share in zip(NAMES, [share_a, 1 - share_a]):
            sid = SUPPLIER[name]
            state = "draining" if name == draining else "selected"
            allocation = {"state": state, "role": "primary" if share else "standby", "share": share,
                          "domain": str(sid), "capacity_per_hour": 100 if state == "selected" else 0}
            extra = self.extras[name]
            extra["a6_dispatch_previous"] = extra["a6_dispatch"]
            extra["a6_dispatch"] = {"model": MODEL, "revision": revision, **allocation}
            self.update(name, extra=extra)
            members[str(self.accounts[name])] = {**extra["a6_pool"], **allocation}
            other = "A" if name == "B" else "B"
            if share and other != draining:
                failovers[str(sid)] = {"domain": str(sid), "merchant_cap": 1, "weights": {str(SUPPLIER[other]): 1}}
        policy = {"group_id": GROUP, "account_ids": list(self.accounts.values()), "members": members,
                  "revision": revision, "observed_at": stamp(now - dt.timedelta(seconds=10)),
                  "expires_at": stamp(now + dt.timedelta(minutes=15)), "feasible": True, "merchant_cap": 1,
                  "failovers": failovers, "continuity_first": True, "continuity_state": "degraded",
                  "normal_merchant_cap": 1, "usable_forecast_per_hour": 100}
        result = self.manage("PUT", f"/channels/{CHANNEL}", {"features_config": {
                             "a6_dispatch": {"version": 1, "models": {MODEL: policy}}}})
        check(result["features_config"]["a6_dispatch"]["models"][MODEL]["revision"] == revision, "channel commit")

    def post(self, fields=None, headers=(), key=None, expected=200):
        before = len(records())
        body = {"model": MODEL, "input": f"fixture input {self.post_count}", **(fields or {})}
        self.post_count += 1
        status, obj, digest = exchange("POST", "/v1/responses", body, (key or self.key)["key"], headers)
        detail = obj.get("error", {})
        check(status == expected, f"turn {self.post_count}: HTTP {status}, expected {expected}, {detail.get('type', '')}: {detail.get('message', '')[:140]}")
        wire = records()[before:]
        if status != 200:
            check(not wire, "a rejected continuation reached the supplier")
            self.rejections += 1
            return status
        check(len(wire) == 1 and wire[0]["valid"] and wire[0]["id"] == obj["id"], "supplier receipt/ownership")
        check(wire[0]["body_sha256"] == digest, "upstream body changed")
        name = obj["output"][0]["content"][0]["text"]
        check(name == wire[0]["owner"] and name in NAMES, "response and TLS credentials disagree")
        return name, obj["id"], obj["conversation"]["id"], wire[0]["headers"]


def equal(values, message):
    check(len(set(values)) == 1, f"{message}: {values}")


def simultaneous_first_posts(fx, mode, report):
    turns = 6
    result = {}
    for kind in ("explicit", "content"):
        barrier = threading.Barrier(turns)
        before = len(records())

        def one(index):
            if kind == "explicit":
                body = {"model": MODEL, "input": f"simultaneous {index}"}
                headers = [("session_id", "concurrent-fixture")]
            else:
                body = {"model": MODEL, "input": [{"role": "user", "content": "simultaneous initial prompt"},
                                                  {"role": "user", "content": f"follow-up {index}"}]}
                headers = []
            barrier.wait(timeout=10)
            status, response, digest = exchange("POST", "/v1/responses", body, fx.key["key"], headers)
            check(status == 200, f"parallel HTTP {status}")
            return response["id"], digest

        with ThreadPoolExecutor(max_workers=turns) as executor:
            client = dict(executor.map(one, range(turns)))
        rows = records()[before:]
        check(len(client) == len(rows) == turns and all(r["valid"] and client.get(r["id"]) == r["body_sha256"]
              for r in rows), "concurrent requests/unique TLS receipts")
        owners = sorted(r["owner"] for r in rows)
        if mode == "v4" and kind == "content":
            check(owners.count("A") == owners.count("B") == 3, "v4 concurrent content reproduction")
        else:
            equal(owners, "atomic first owner for " + kind)
        result[kind] = {name: owners.count(name) for name in NAMES}
        fx.post_count += turns
    report["concurrent_first_requests"] = result


def common(fx, mode, report):
    fx.policy(0.5)
    headers = {}
    for idx, name in enumerate(HEADERS):
        # RFC 9110 header names are case-insensitive. Keep punctuation exact.
        values = [fx.post(headers=[(name.swapcase() if i == 1 else name, f" opaque.{idx}-not-a-uuid ")])
                  for i in range(4)]
        owners = [x[0] for x in values]
        equal(owners, name)
        check(all(x[3].get(name) == f"opaque.{idx}-not-a-uuid" for x in values)
              if name in ("session_id", "conversation_id") else all(name not in x[3] for x in values),
              f"provider header whitelist for {name}")
        headers[name] = {"owners": owners, "forwarded_on_tls": name in values[0][3]}
    report["header_forms"] = headers
    if mode == "stock":
        stock_ttl = redis("TTL", stock_key("opaque.1-not-a-uuid", "xxhash64"))
        check(3590 <= stock_ttl <= 3600, f"unexpected stock current TTL: {stock_ttl}")
        report["stock_default_session_ttl_seconds"] = stock_ttl
    cache = [fx.post({"prompt_cache_key": "fixture.stable-cache"})[0] for _ in range(4)]
    equal(cache, "prompt_cache_key")
    report["prompt_cache_key"] = cache
    # The same opening request plus growing history must resolve to one stock GenerateSessionHash.
    history = [{"role": "developer", "content": "fixture prefix"}, {"role": "user", "content": "fixed first question"}]
    content = []
    for i in range(6):
        content.append(fx.post({"input": history, "instructions": "fixture instructions"})[0])
        history += [{"role": "assistant", "content": "fixture answer"}, {"role": "user", "content": f"follow-up {i}"}]
    if mode == "v4":
        check(len(set(content)) == 2 and all(a != b for a, b in zip(content, content[1:])), "v4 fallback reproduction")
    else:
        equal(content, "stock content affinity")
    report["headerless_full_history"] = content
    if mode != "stock":
        # Distinct content anchors must still create weighted first dispatches.
        fresh = [fx.post()[0] for _ in range(8)]
        check(fresh.count("A") == fresh.count("B") == 4, "independent fresh sessions lost 50/50 weighting")
        report["independent_requests_at_50_percent"] = fresh
        # A test supplier may accept arbitrary body fields. These fields still do not supply a routing ID.
        ignored = {}
        variants = {
            "body_session_id": ({"session_id": "same"}, []),
            "body_conversation_id": ({"conversation_id": "same"}, []),
            "metadata_session_id": ({"metadata": {"session_id": "same"}}, []),
            "conversation-id_header": ({}, [("conversation-id", "same")]),
            "request-id_header": ({}, [("X-Request-ID", "same")]),
        }
        for label, (fields, aliases) in variants.items():
            seen = [fx.post(fields, aliases)[0] for _ in range(4)]
            check(seen.count("A") == seen.count("B") == 2, f"unexpected identity from {label}")
            ignored[label] = seen
        report["unrecognized_as_sticky_ids_with_changing_prompts"] = ignored
        simultaneous_first_posts(fx, mode, report)


def stock_import(fx, mode, report):
    # Seed the literal Redis formats as generated by stock. Keep both accounts eligible.
    # B has zero first-dispatch weight in the native plan. An observed B is evidence of adoption.
    fx.policy(1)
    migration = {}
    for scheme in ("xxhash64", "sha256"):
        value = "fixture-stock-" + scheme
        key = stock_key(value, scheme)
        check(redis("SET", key, fx.accounts["B"], "EX", 600) == "OK", "seed stock entry")
        owners = [fx.post(headers=[("session_id", value)])[0] for _ in range(2)]
        expected = "A" if mode == "v4" else "B"
        check(owners == [expected, expected], f"stock {scheme} before first native pin: {owners}")
        migration[scheme] = owners
    report["stock_group_binding_to_B"] = migration
    first_user = "fixture migrated content"
    stock_seed = "compat_cs_model=" + MODEL + "|instructions=fixture|first_user=" + json.dumps(first_user)
    redis("SET", stock_key(stock_seed, "xxhash64"), fx.accounts["B"], "EX", 600)
    fields = {"instructions": "fixture", "input": [{"role": "user", "content": first_user}]}
    initial = fx.post(fields)[0]
    fields["input"].append({"role": "user", "content": "fixture next turn"})
    next_owner = fx.post(fields)[0]
    expected = "A" if mode == "v4" else "B"
    check([initial, next_owner] == [expected, expected], "stock content hash migration")
    report["stock_content_group_binding_to_B"] = [initial, next_owner]


def native(fx, mode, report):
    fx.policy(1)
    seed = "fixture-primary-session"
    header = [("session_id", seed)]
    a, first, conv, _ = fx.post(headers=header)
    check(a == "A", "initial primary")
    owner_key = native_key(fx.uid, fx.kid, "session", seed)
    response_key = native_key(fx.uid, fx.kid, "response", first)
    ttl = redis("TTL", owner_key)
    check(2591990 <= ttl <= 2592000 and redis("TTL", response_key) >= 2591990, "expected 30 day pins")
    redis("EXPIRE", owner_key, 60)
    fx.policy(0)
    fx.post(headers=header)
    renewed = redis("TTL", owner_key)
    check(renewed >= 2591990, "active session TTL did not refresh")
    redis("SET", stock_key(seed, "xxhash64"), fx.accounts["B"], "EX", 600)
    check(fx.post(headers=header)[0] == a, "group-wide preference overrode an established native owner")
    redis("SET", stock_key("stock-prefers-B", "xxhash64"), fx.accounts["B"], "EX", 600)
    check(fx.post({"previous_response_id": first}, [("session_id", "stock-prefers-B")])[0] == a,
          "group-wide preference overrode an owned previous response")
    check(fx.post({"previous_response_id": first})[0] == a, "existing response moved after revision")
    check(fx.post({"conversation": conv})[0] == a and fx.post({"conversation": {"id": conv}})[0] == a,
          "supplier-issued conversation string/object")
    b, second, sse_conv, _ = fx.post({"stream": True}, [("session-id", "fixture-B")])
    check(b == "B" and fx.post({"previous_response_id": second})[0] == b
          and fx.post({"conversation": sse_conv})[0] == b, "SSE response/conversation ownership")
    check(fx.post(headers=[("X-Conversation-ID", seed)])[0] == a
          and fx.post({"prompt_cache_key": seed})[0] == a, "same opaque ID across supported forms")
    check(fx.post({"prompt_cache_key": "fixture-B"}, [("SESSION-ID", seed), ("conversation_id", "fixture-B")])[0] == a,
          "header precedence over other headers and cache key")
    previous_with_shared_cache = {"previous_response_id": first, "prompt_cache_key": "fixture-B"}
    if mode == "v4":
        fx.post(previous_with_shared_cache, expected=409)
        shared_key_status = 409
    else:
        check(fx.post(previous_with_shared_cache)[0] == a, "shared cache key overrode authenticated continuation")
        shared_key_status = 200
    check(fx.post({"prompt_cache_key": "fixture-B"})[0] == b, "owned continuation re-bound a shared cache key")
    shared_content = {"input": [{"role": "user", "content": "independent fixture conversation"}]}
    check(fx.post(shared_content)[0] == b and fx.post({**shared_content, "previous_response_id": first})[0] == a
          and fx.post(shared_content)[0] == b, "owned continuation overrode an independent content preference")
    # This assertion compares new native scopes without a separate stock migration hint.
    redis("DEL", stock_key(seed, "xxhash64"), stock_key(seed, "sha256"))
    other_key = fx.mint(fx.token)
    _, operator_key, _ = fx.user("second")
    for k in [other_key, operator_key]:
        fx.post({"previous_response_id": first}, key=k, expected=409)
        fx.post({"conversation": conv}, key=k, expected=409)
    check(fx.post(headers=header, key=other_key)[0] == "B", "same literal session across native API keys")
    check(fx.post(headers=header, key=operator_key)[0] == "B", "same literal session across native users")
    fx.post({"previous_response_id": "resp_fixture_unknown"}, expected=409)
    fx.post({"previous_response_id": "msg_fixture_unknown"}, expected=400)
    fx.post({"previous_response_id": first}, [("session_id", "fixture-B")], expected=409)
    fx.post({"conversation": {"id": "conv_unknown"}}, expected=409)
    fx.post(headers=[("X-Codex-Turn-State", "synthetic")], expected=409)
    fx.post({"input": [{"type": "item_reference", "id": "msg_fixture"}]}, expected=409)
    fx.post(headers=[("X-Codex-Turn-State", "synthetic"), ("session_id", "unseen")], expected=409)
    # A group-wide stock session preference has no user/key ownership information.
    redis("SET", stock_key("stock-unowned-state", "xxhash64"), fx.accounts["B"], "EX", 600)
    fx.post(headers=[("X-Codex-Turn-State", "synthetic"), ("session_id", "stock-unowned-state")], expected=409)
    check(fx.post(headers=header + [("X-Codex-Turn-State", "synthetic")])[0] == a, "known turn-state")
    fx.post(headers=[("session_id", "a"), ("session_id", "b")], expected=409)
    fx.post({"prompt_cache_key": {"id": "not a string"}}, expected=409)
    fx.post(headers=[("session-id", "a" * 1025)], expected=409)
    fx.post(headers=[("session-id", "a" * 1024)])
    fx.post({"prompt_cache_key": "界" * 342}, expected=409)
    fx.post({"previous_response_id": ""}, expected=409)
    # Simulate importing the previous sidecar's credential/model-scoped SHA-256 record.
    legacy_session = "sidecar-legacy"
    legacy_scope = array_digest(fx.key["key"], MODEL)
    legacy_key = f"a6:native:{{{GROUP}-{CHANNEL}}}:legacy:" + array_digest(legacy_scope, "session", legacy_session)
    old_owner = redis("GET", owner_key)
    check(old_owner is not None and redis("SET", legacy_key, old_owner, "EX", 600) == "OK", "seed previous sidecar")
    check(fx.post(headers=[("session_id", legacy_session)])[0] == a, "sidecar import to zero-weight A")
    check(redis("GET", native_key(fx.uid, fx.kid, "session", legacy_session)) == old_owner, "sidecar import copy")
    # Remove the native response pin, leaving Sub2API's own response/user/key store.
    check(redis("DEL", response_key) == 1, "remove only fixture native response key")
    fx.post({"previous_response_id": first}, key=other_key, expected=409)
    check(fx.post({"previous_response_id": first})[0] == a, "stock response + authenticated owner fallback")
    fx.policy(0, draining="A")
    draining = [fx.post(headers=header)[0], fx.post({"previous_response_id": first})[0]]
    check(draining == ["A", "A"] and fx.post()[0] == "B", "draining A accepts only owned continuations")
    fx.update("A", status="inactive")
    fx.post(headers=header, expected=503)
    fx.post({"previous_response_id": first}, expected=503)
    check(fx.post()[0] == "B", "fresh request after disabling A")
    redis("SET", stock_key("stock-prefers-unhealthy-A", "xxhash64"), fx.accounts["A"], "EX", 600)
    check(fx.post(headers=[("session_id", "stock-prefers-unhealthy-A")])[0] == "B",
          "an unavailable stock preference blocked/replaced the active first-dispatch account")
    fx.update("A", status="active")
    fx.update("A", extra={**fx.extras["A"], "model_rate_limits": {MODEL: {"rate_limit_reset_at":
              stamp(dt.datetime.now(dt.timezone.utc) + dt.timedelta(minutes=10))}}})
    fx.post(headers=header, expected=503)
    fx.update("A", extra={**fx.extras["A"], "model_rate_limits": {}})
    check(fx.post(headers=header)[0] == "A", "restored A cannot resume its own session")
    report["native_continuity"] = {"native_pin_initial_ttl_seconds": ttl, "ttl_after_refresh_seconds": renewed,
        "healthy_at_zero_share": a, "healthy_draining": draining, "disabled_own_session_http": 503,
        "model_cooldown_own_session_http": 503, "restored_original_owner": "A",
        "separate_downstream_key": "B", "separate_user": "B", "cross_key_prior_http": 409,
        "unknown_prior_http": 409, "conflicting_known_owners_http": 409, "sidecar_imported_owner": a,
        "stock_session_preference_cannot_authorize_turn_state_http": 409,
        "native_owner_over_conflicting_stock_preference": a, "owned_response_over_stock_preference": a,
        "owned_response_with_unrelated_shared_cache_key_http": shared_key_status,
        "fresh_session_with_unhealthy_stock_target": "B",
        "stock_response_with_proven_tenant_and_key": a, "json_conversation_string_or_object": a,
        "sse_predecessor_and_conversation": b, "duplicate_session_header_http": 409, "max_key_bytes": 1024}


def main():
    requested_mode = sys.argv[1]
    mode = "v4" if requested_mode == "v4-rebuild" else requested_mode
    fx = Gateway()
    report = {"mode": requested_mode, "image_id": os.environ["FIXTURE_IMAGE_ID"],
              "executable_sha256": os.environ["FIXTURE_BINARY_SHA256"], "internal_docker_network": True}
    common(fx, mode, report)
    stock_import(fx, mode, report)
    if mode != "stock":
        native(fx, mode, report)
    else:
        original, response, _, _ = fx.post()
        other_key = fx.mint(fx.token)
        _, separate_user, _ = fx.user("other-stock-user")
        check(fx.post({"previous_response_id": response}, key=other_key)[0] == original, "stock same-user key rollover")
        fx.post({"previous_response_id": response}, key=separate_user, expected=400)
        report["stock_previous_response_scope"] = {"same_user_other_key": 200, "different_user": 400}
    rows = records()
    check(len(rows) == fx.post_count - fx.rejections and all(row["valid"] for row in rows), "all TLS receipts")
    report.update(tested_at=stamp(dt.datetime.now(dt.timezone.utc)), http_responses_posts=fx.post_count,
                  verified_mock_supplier_posts=len(rows), rejected_without_supplier_post=fx.rejections,
                  external_supplier_calls=0)
    print(json.dumps(report, indent=2, sort_keys=True))


if __name__ == "__main__":
    main()
