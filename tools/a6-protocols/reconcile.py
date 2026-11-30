"""Join supplier receipts and actual buyer responses to native audit, billing, dedup and balances."""

import collections
import json
import pathlib
import sys
from decimal import Decimal

from catalog import CHAT, LEGACY, MESSAGES, PRODUCTS, RESPONSES


def reconcile(client, database, trace):
    errors = dict(client["failures"])

    def verify(condition, check, detail):
        if not condition:
            errors.setdefault(check, str(detail))

    rows = client["requests"]
    observed = {r["rid"]: r for r in rows if r["rid"]}
    usage = {row["request_id"]: row for row in database["usage"]}
    audit = {row["request_id"]: row for row in trace}
    dedup = {(rid, key) for rid, key in database["dedup"]}
    paid = [r for r in rows if r["status"] == 200]
    sums = collections.defaultdict(Decimal)
    summary = collections.Counter()
    samples = {}
    catalog = {product.model: product for product in PRODUCTS}
    verify(len(usage) == len(database["usage"]), "duplicate usage request ID", list(usage))
    verify(len(trace) == len(audit), "duplicate audit request ID", len(trace))
    verify(len(database["dedup"]) == len(dedup) == len(paid), "one billing deduction per success",
           [len(database["dedup"]), len(dedup), len(paid)])
    verify(len(paid) == len(usage), "one native usage row per success", [len(paid), len(usage)])
    verify(set(audit).issubset(observed), "audit request IDs appear on downstream responses", len(set(audit) - observed.keys()))
    if client["mode"] == "publisher":
        paid_models = {row["scope"] for row in paid}
        verify({RESPONSES.model, CHAT.model, MESSAGES.model} <= paid_models, "all three published models served a customer",
               sorted(paid_models))
    if client["mode"] == "publisher-baseline":
        verify(not rows and not trace and not usage and not dedup, "incompatible gateway has zero purchases and charges",
               [len(rows), len(trace), len(usage), len(dedup)])

    for request in rows:
        rid = request["rid"]
        native = audit.get(rid)
        ledger = usage.get("client:" + (rid or ""))
        product = catalog[request["scope"]]
        managed = product.managed and (client["mode"] != "baseline" or product == LEGACY)
        if managed and request["posts"]:
            verify(native is not None, "managed attempt has matching audit ID", request)
        if not managed:
            verify(native is None, "ordinary gateway does not emit managed audit", request)
        if native:
            verify(native["native_client_request_id"] == rid and native["source"] == "sub2_native",
                   "native audit identity", [rid, native])
            verify(native["upstream_attempted"] == bool(request["posts"]) and
                   native["http_status"] == request["status"], "native transport and status", [request, native])
            if request["posts"]:
                sid = request["sid"]
                expected = {"model": request["model"], "group_id": request["group"], "account_id": request["account"],
                            "policy_channel_id": request["channel"], "supplier_id": sid,
                            "channel_id": sid + 1000, "listing_id": sid + 2000, "stream": request["stream"],
                            "plan_version": request["revision"]}
                if client["mode"] != "baseline":
                    expected["protocol"] = {"/v1/responses": "responses", "/v1/messages": "messages",
                                            "/v1/chat/completions": "chat_completions"}.get(request["path"])
                verify(all(native.get(k) == v for k, v in expected.items()),
                       "audit committed merchant/model/revision", [rid, expected, native])
                expected_outcome = "success" if request["status"] == 200 else "upstream_error"
                verify(native["outcome"] == expected_outcome, "native audit outcome", [rid, native["outcome"], expected_outcome])
                if expected_outcome == "success":
                    wire_input = 16 if product.protocol == "messages" else 20
                    actual = [native["input_tokens"], native["output_tokens"], native["cached_input_tokens"],
                              native["cache_creation_input_tokens"] or 0]
                    expected_counts = [wire_input, 6, 4, 2 if product.protocol == "messages" else 0]
                    verify(actual == expected_counts, "audit matches supplier token meters", [request["scope"], actual, expected_counts])
                    verify(bool(native["terminal"]), "managed JSON/SSE terminal", [rid, native])
                request["audit_outcome"] = native["outcome"]
        if request["status"] != 200:
            verify(ledger is None, "no inference charge for rejected/failed attempt", [request, ledger])
            continue
        verify(ledger is not None and ("client:" + (rid or ""), request["key"]) in dedup,
               "downstream ID joins usage and billing deduction", [rid, request["key"]])
        if not ledger:
            continue
        expected = {"api_key_id": request["key"], "account_id": request["account"], "group_id": request["group"],
                    "model": request["model"], "stream": request["stream"],
                    "inbound_endpoint": request["path"], "upstream_endpoint": request["path"]}
        verify(all(ledger.get(k) == v for k, v in expected.items()), "native usage account/model/path", [rid, expected, ledger])
        counts = [ledger[k] for k in ("input_tokens", "output_tokens", "cache_read_tokens", "cache_creation_tokens")]
        intended = [16, 6, 4, 2 if product.protocol == "messages" else 0]
        verify(counts == intended, "billing splits uncached input/output/cache read/write", [request["scope"], counts, intended])
        amount = Decimal(ledger["actual_cost"])
        expected_amount = sum(Decimal(price) * count for price, count in zip(["0.001", "0.002", "0.0005", "0.003"], intended))
        verify(amount == expected_amount, "published prices equal actual native charge", [request["scope"], amount, expected_amount])
        sums[str(ledger["user_id"])] += amount
        summary[request["scope"]] += 1
        request["actual_cost"] = str(amount)
        label = request["scope"] + (" SSE" if request["stream"] else " JSON")
        if label not in samples and request.get("upstream_attempts"):
            samples[label] = {
                "gateway_response_request_id": rid,
                "supplier_receipt": request["upstream_attempts"][0],
                "native_audit": {k: native.get(k) for k in (
                    "native_client_request_id", "protocol", "group_id", "account_id", "supplier_id", "listing_id",
                    "plan_version", "outcome", "terminal", "input_tokens", "output_tokens", "cached_input_tokens",
                    "cache_creation_input_tokens")} if native else None,
                "usage_log": ledger,
                "billing_dedup": ["client:" + rid, request["key"]],
            }

    debited = {}
    for uid, initial in client["initial_balances"].items():
        actual = Decimal(initial) - Decimal(database["balances"][uid])
        verify(actual == sums[uid], "buyer balance reconciles to all native charges", [uid, actual, sums[uid]])
        debited[uid] = str(actual)
    client.update(internal_docker_network=True, external_supplier_calls=0, gateway_restarts_during_scenario=0,
                  billing_rows=len(database["usage"]), billing_dedup_rows=len(dedup), audit_rows=len(trace),
                  verified_http_posts=len(rows), supplier_posts=sum(r["posts"] for r in rows),
                  maximum_supplier_posts_per_request=max((r["posts"] for r in rows), default=0), example_joins=samples,
                  rejected_before_supplier=sum(r["posts"] == 0 for r in rows), successes_by_model=dict(summary),
                  total_customer_debit=str(sum(sums.values())), buyer_balance_deltas=debited, failures=errors)
    return client


if __name__ == "__main__":
    client, database, audit_file = map(pathlib.Path, sys.argv[1:])
    report = reconcile(json.loads(client.read_text()), json.loads(database.read_text()),
                       [json.loads(line) for line in audit_file.read_text().splitlines()])
    print(json.dumps(report, indent=2, ensure_ascii=False, sort_keys=True))
    if report["failures"]:
        print(json.dumps(report["failures"], ensure_ascii=False, indent=2), file=sys.stderr)
        sys.exit(1)
