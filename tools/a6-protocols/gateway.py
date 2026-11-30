"""Configure an isolated gateway through the native administrator and buyer APIs."""

import datetime as dt
import hashlib
import http.client
import json
import os
import socket
from urllib.request import urlopen

from catalog import credential


def check(condition, label):
    if not condition:
        raise AssertionError(label)


def exchange(method, path, body=None, token=None, headers=None):
    raw = None if body is None else json.dumps(body, ensure_ascii=False, separators=(",", ":")).encode()
    request_headers = dict(headers or {})
    if token:
        request_headers["Authorization"] = "Bearer " + token
    if raw is not None:
        request_headers["Content-Type"] = "application/json"
    conn = http.client.HTTPConnection("127.0.0.1", 8080, timeout=30)
    try:
        conn.request(method, path, raw, request_headers)
        response = conn.getresponse()
        data = response.read()
        media = response.getheader("Content-Type", "").split(";")[0].lower()
        if media == "text/event-stream":
            result = []
            name = None
            for line in data.splitlines():
                if not line:
                    name = None
                elif line.startswith(b"event:"):
                    name = line[6:].strip().decode()
                elif line.startswith(b"data:"):
                    value = line[5:].strip()
                    result.append([name, "[DONE]" if value == b"[DONE]" else json.loads(value)])
        else:
            result = json.loads(data) if data else None
        return response.status, result, response.getheader("X-Client-Request-ID"), media, hashlib.sha256(raw or b"").hexdigest()
    finally:
        conn.close()


def records():
    with urlopen("http://supplier:8088/records", timeout=5) as response:
        return json.load(response)


def price_card(product):
    return {"platform": product.platform, "models": [product.model], "billing_mode": "token",
            "input_price": 0.001, "output_price": 0.002, "cache_read_price": 0.0005, "cache_write_price": 0.003}


class Admin:
    def __init__(self):
        self.dns = os.environ["FIXTURE_DNS"]
        check(socket.gethostbyname(self.dns) == socket.gethostbyname("supplier"), "private TLS alias")
        self.password = os.environ["FIXTURE_PASSWORD"]
        self.token = self.login("admin@fixture.invalid")
        self.users = {}

    @staticmethod
    def api(method, path, body=None, token=None):
        status, result, *_ = exchange(method, "/api/v1" + path, body, token)
        check(status < 300 and result["code"] == 0,
              f"{method} {path} returned {status}: {result.get('message', '')[:180]}")
        return result["data"]

    def manage(self, method, path, body=None):
        return self.api(method, "/admin" + path, body, self.token)

    def login(self, email):
        return self.api("POST", "/auth/login", {"email": email, "password": self.password})["access_token"]

    def user(self, name, scopes, balance=100):
        email = name + "@fixture.invalid"
        user = self.manage("POST", "/users", {"email": email, "password": self.password, "balance": balance,
                           "concurrency": 8, "allowed_groups": [s.group for s in scopes]})
        self.users[user["id"]] = balance
        return self.login(email)

    def key(self, token, scope, quota=None):
        data = {"name": "local buyer", "group_id": scope.group}
        if quota is not None:
            data["quota"] = quota
        return self.api("POST", "/keys", data, token)


class Scope:
    def __init__(self, admin, product):
        self.admin, self.product = admin, product
        self.accounts, self.extras = {}, {}
        self.sequence = 0
        data = {"name": "Test " + product.model, "platform": product.platform, "is_exclusive": True,
                "rate_multiplier": 1, "subscription_type": "standard",
                "model_allowlist": {"enabled": True, "models": [product.model]}}
        if product.managed and not product.legacy:
            data["description"] = "a6-procurement:v1"
        self.group = admin.manage("POST", "/groups", data)["id"]
        channel = {"name": "Channel " + product.model, "group_ids": [self.group], "billing_model_source": "upstream",
                   "restrict_models": False, "model_mapping": {}, "model_pricing": [price_card(product)]}
        if product.managed:
            channel["features_config"] = self.features({})
        self.channel = admin.manage("POST", "/channels", channel)["id"]
        if product.legacy:
            check((self.group, self.channel) == (2, 1), "isolated legacy group/channel")
        for sid in product.supplier_ids:
            extra = {"anthropic_passthrough": True} if product.platform == "anthropic" else {
                "openai_passthrough": False, "openai_ws_force_http": True,
                "openai_responses_mode": "force_chat_completions" if product.protocol == "chat_completions" else "force_responses"}
            if product.managed:
                pool = {"version": 1, "model": product.model, "supplier_id": sid, "channel_id": sid + 1000,
                        "listing_id": sid + 2000}
                if not product.legacy:
                    pool["protocol"] = product.protocol
                extra.update(a6_pool=pool, a6_dispatch_pending=True, a6_dispatch={
                    "model": product.model, "state": "managed_pending", "share": 0, "role": "standby", "domain": str(sid)})
            base = f"https://{admin.dns}" + ("" if product.platform == "anthropic" else "/v1")
            account = {"name": f"A6 S{sid}" if product.managed else "ordinary test account",
                       "platform": product.platform, "type": "apikey", "group_ids": [self.group],
                       "credentials": {"api_key": credential(sid), "base_url": base,
                                       "model_mapping": {product.model: product.model}},
                       "extra": extra, "concurrency": 4, "priority": 50}
            self.accounts[sid] = admin.manage("POST", "/accounts", account)["id"]
            self.extras[sid] = extra

    def features(self, models):
        marker = {"version": 1, "models": models}
        if not self.product.legacy:
            marker["protocol"] = self.product.protocol
        return {"a6_dispatch": marker}

    def account(self, sid, **fields):
        self.admin.manage("PUT", f"/accounts/{self.accounts[sid]}", fields)

    def policy(self, share=0.5, enabled=True):
        product = self.product
        self.sequence += 1
        revision = f"{self.sequence:016x}"
        members, failovers = {}, {}
        for sid, value in zip(product.supplier_ids, [share, 1 - share]):
            extra = self.extras[sid]
            allocation = {"state": "selected" if enabled else "halted", "role": "primary" if enabled and value else "standby",
                          "share": value if enabled else 0, "domain": str(sid), "capacity_per_hour": 100 if enabled else 0}
            extra["a6_dispatch_previous"] = extra["a6_dispatch"]
            extra["a6_dispatch"] = {"model": product.model, "revision": revision, **allocation}
            self.account(sid, extra=extra)
            members[str(self.accounts[sid])] = {**extra["a6_pool"], **allocation}
            if enabled and value:
                other = next(n for n in product.supplier_ids if n != sid)
                failovers[str(sid)] = {"domain": str(sid), "merchant_cap": 1, "weights": {str(other): 1}}
        now = dt.datetime.now(dt.timezone.utc)
        committed = {"group_id": self.group, "account_ids": list(self.accounts.values()), "members": members,
                     "revision": revision, "observed_at": (now - dt.timedelta(seconds=5)).isoformat(),
                     "expires_at": (now + dt.timedelta(minutes=45)).isoformat(), "feasible": enabled, "merchant_cap": 1,
                     "failovers": failovers, "continuity_first": True, "normal_merchant_cap": 1,
                     "continuity_state": "degraded", "usable_forecast_per_hour": 100}
        if not product.legacy:
            committed.update(protocol=product.protocol, enabled=enabled)
        marker = self.features({product.model: committed})
        ch = self.admin.manage("PUT", f"/channels/{self.channel}", {"features_config": marker})
        check(ch["features_config"]["a6_dispatch"]["models"][product.model]["revision"] == revision, "policy read-back")
        self.revision = revision
