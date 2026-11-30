"""TLS supplier with independent credentials, protocol envelopes and per-POST receipts."""

import hashlib
import json
import ssl
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from catalog import PRODUCTS, credential


def compact(value):
    return json.dumps(value, separators=(",", ":"), ensure_ascii=False).encode()


def responses(rid, model, text, previous_conversation):
    msg = {"id": "msg_" + rid, "type": "message", "role": "assistant", "status": "completed",
           "content": [{"type": "output_text", "text": text, "annotations": []}]}
    result = {"id": rid, "object": "response", "created_at": 1700000000, "model": model, "status": "completed",
              "conversation": {"id": previous_conversation or "conv_" + rid}, "output": [msg],
              "usage": {"input_tokens": 20, "output_tokens": 6, "total_tokens": 26,
                        "input_tokens_details": {"cached_tokens": 4}}}
    return result, [
        ("response.created", {"type": "response.created", "response": {**result, "output": [], "status": "in_progress"}}),
        ("response.output_text.delta", {"type": "response.output_text.delta", "delta": text}),
        ("response.completed", {"type": "response.completed", "response": result}),
    ]


def chat(rid, model, text):
    base = {"id": rid, "created": 1700000000, "model": model, "system_fingerprint": "fp_local_fixture"}
    usage = {"prompt_tokens": 20, "completion_tokens": 6, "total_tokens": 26,
             "prompt_tokens_details": {"cached_tokens": 4}}
    result = {**base, "object": "chat.completion",
              "choices": [{"index": 0, "message": {"role": "assistant", "content": text}, "finish_reason": "stop"}],
              "usage": usage}
    chunk = {**base, "object": "chat.completion.chunk"}
    return result, [
        (None, {**chunk, "choices": [{"index": 0, "delta": {"role": "assistant", "content": text},
                                      "finish_reason": None}]}),
        (None, {**chunk, "choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}]}),
        (None, {**chunk, "choices": [], "usage": usage}),
        (None, "[DONE]"),
    ]


def messages(rid, model, text):
    content = [{"type": "text", "text": text}]
    usage = {"input_tokens": 16, "output_tokens": 6, "cache_read_input_tokens": 4,
             "cache_creation_input_tokens": 2}
    msg = {"id": rid, "type": "message", "role": "assistant", "model": model, "content": content,
           "stop_reason": "end_turn", "stop_sequence": None, "usage": usage}
    start = {**msg, "content": [], "stop_reason": None, "usage": {**usage, "output_tokens": 0}}
    data = [
        {"type": "message_start", "message": start},
        {"type": "content_block_start", "index": 0, "content_block": {"type": "text", "text": ""}},
        {"type": "content_block_delta", "index": 0, "delta": {"type": "text_delta", "text": text}},
        {"type": "content_block_stop", "index": 0},
        {"type": "message_delta", "delta": {"stop_reason": "end_turn", "stop_sequence": None},
         "usage": {"output_tokens": 6}},
        {"type": "message_stop"},
    ]
    return msg, [(event["type"], event) for event in data]


class Supplier(BaseHTTPRequestHandler):
    receipts = []
    owners = {}
    lock = threading.Lock()
    auth = {credential(sid): (product, sid) for product in PRODUCTS for sid in product.supplier_ids}

    def log_message(self, *_):
        pass

    def reply(self, status, media, raw, rid=None):
        self.send_response(status)
        self.send_header("Content-Type", media)
        self.send_header("Content-Length", str(len(raw)))
        if rid:
            self.send_header("X-Request-ID", "upstream-" + rid)
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):
        if self.server.server_port == 8088 and self.path == "/records":
            with self.lock:
                rows = list(self.receipts)
            self.reply(200, "application/json", compact(rows))
        else:
            self.reply(404, "application/json", b"{}")

    def do_POST(self):
        if self.server.server_port != 443:
            return self.reply(404, "application/json", b"{}")
        raw = self.rfile.read(int(self.headers.get("Content-Length") or "0"))
        body = json.loads(raw)
        key = self.headers.get("x-api-key") or self.headers.get("Authorization", "").removeprefix("Bearer ")
        product, sid = self.auth.get(key, (None, None))
        previous = body.get("previous_response_id")
        conversation = body.get("conversation")
        if isinstance(conversation, dict):
            conversation = conversation.get("id")
        with self.lock:
            serial = len(self.receipts) + 1
            valid = bool(product and self.path == product.supplier_path and body.get("model") == product.model)
            if valid and product.protocol == "messages":
                valid = self.headers.get("x-api-key") == key and self.headers.get("anthropic-version") == "2023-06-01"
                if product.managed:
                    valid = valid and self.headers.get("Authorization") == "Bearer " + key
            if valid and product.protocol != "messages":
                valid = self.headers.get("Authorization") == "Bearer " + key
            valid = valid and all(not val or self.owners.get(val) == sid for val in [previous, conversation])
            status = 400 if not valid else 503 if b"fixture-supplier-error" in raw else 200
            stem = {"responses": "resp_", "messages": "msg_", "chat_completions": "chatcmpl-"}
            rid = stem.get(product.protocol if product else "", "err_") + f"local{serial:04d}"
            text = f"local-receipt-{serial}-S{sid}"
            if status == 200 and product.protocol == "responses":
                result, frames = responses(rid, product.model, text, conversation)
                self.owners[rid] = self.owners[result["conversation"]["id"]] = sid
            elif status == 200 and product.protocol == "chat_completions":
                result, frames = chat(rid, product.model, text)
            elif status == 200:
                result, frames = messages(rid, product.model, text)
            else:
                result, frames = {"type": "error", "error": {"type": "api_error", "message": "fixture supplier error"}}, []
            record = {"serial": serial, "sid": sid, "valid": valid, "status": status, "path": self.path,
                      "model": body.get("model"), "body": body, "body_sha256": hashlib.sha256(raw).hexdigest(),
                      "result": result, "frames": frames}
            self.receipts.append(record)
        if status != 200 or not body.get("stream"):
            return self.reply(status, "application/json", compact(result), rid)
        wire = bytearray()
        for name, data in frames:
            if name:
                wire.extend(b"event: " + name.encode() + b"\n")
            wire.extend(b"data: " + (data.encode() if isinstance(data, str) else compact(data)) + b"\n\n")
        self.reply(200, "text/event-stream", bytes(wire), rid)


if __name__ == "__main__":
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.load_cert_chain("/tls/server.crt", "/tls/server.key")
    upstream = ThreadingHTTPServer(("", 443), Supplier)
    upstream.socket = tls.wrap_socket(upstream.socket, server_side=True)
    threading.Thread(target=upstream.serve_forever, daemon=True).start()
    ThreadingHTTPServer(("", 8088), Supplier).serve_forever()
