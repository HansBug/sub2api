"""A local Responses endpoint that identifies the supplier by its per-run API credential."""

import hashlib
import hmac
import json
import os
import ssl
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

NAMES = ("A", "B")
HEADERS = ("session-id", "session_id", "conversation_id", "X-Session-Affinity",
           "X-Session-Id", "X-OpenCode-Session", "X-Conversation-ID")


def credential(name):
    secret = os.environ["FIXTURE_SECRET"].encode()
    return hmac.new(secret, name.encode(), "sha256").hexdigest()


class Supplier(BaseHTTPRequestHandler):
    records = []
    owners = {}
    lock = threading.Lock()

    def log_message(self, *_):
        pass

    def reply(self, status, data):
        raw = json.dumps(data).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):
        if self.server.server_port != 8088 or self.path != "/records":
            return self.reply(404, {})
        with self.lock:
            rows = list(self.records)
        self.reply(200, rows)

    def do_POST(self):
        if self.server.server_port != 443 or self.path != "/v1/responses":
            return self.reply(404, {})
        raw = self.rfile.read(int(self.headers["Content-Length"]))
        body = json.loads(raw)
        owner = next((name for name in NAMES
                      if self.headers.get("Authorization") == "Bearer " + credential(name)), None)
        prior = body.get("previous_response_id")
        conv = body.get("conversation")
        if isinstance(conv, dict):
            conv = conv.get("id")
        with self.lock:
            serial = len(self.records) + 1
            rid = f"resp_fixture_{serial}"
            issued_conv = conv or f"conv_fixture_{serial}"
            valid = bool(owner and (not prior or self.owners.get(prior) == owner)
                         and (not conv or self.owners.get(conv) == owner))
            if valid:
                self.owners[rid] = self.owners[issued_conv] = owner
            self.records.append({"owner": owner, "valid": valid, "id": rid,
                                 "body_sha256": hashlib.sha256(raw).hexdigest(),
                                 "headers": {k: self.headers.get(k) for k in HEADERS if self.headers.get(k)}})
        if not valid:
            return self.reply(400, {"error": {"message": "unexpected fixture credential or owner"}})
        obj = {"id": rid, "object": "response", "model": body["model"], "status": "completed",
               "conversation": {"id": issued_conv}, "output": [{"id": f"msg_{serial}", "type": "message",
               "role": "assistant", "content": [{"type": "output_text", "text": owner}]}],
               "usage": {"input_tokens": 8, "output_tokens": 2, "total_tokens": 10}}
        if not body.get("stream"):
            return self.reply(200, obj)
        events = [{"type": "response.created", "response": {**obj, "status": "in_progress", "output": []}},
                  {"type": "response.output_text.delta", "delta": owner}, {"type": "response.completed", "response": obj}]
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        for event in events:
            self.wfile.write(("event: " + event["type"] + "\ndata: " + json.dumps(event) + "\n\n").encode())
        self.wfile.write(b"data: [DONE]\n\n")


if __name__ == "__main__":
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain("/tls/server.crt", "/tls/server.key")
    supplier = ThreadingHTTPServer(("", 443), Supplier)
    supplier.socket = context.wrap_socket(supplier.socket, server_side=True)
    threading.Thread(target=supplier.serve_forever, daemon=True).start()
    ThreadingHTTPServer(("", 8088), Supplier).serve_forever()
