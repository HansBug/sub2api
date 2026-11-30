"""Synthetic products, suppliers and local test credentials."""

import hashlib
import hmac
import os
from dataclasses import dataclass


@dataclass(frozen=True)
class Product:
    model: str
    protocol: str
    supplier_ids: tuple[int, ...]
    managed: bool = True
    legacy: bool = False

    @property
    def platform(self):
        return "anthropic" if self.protocol == "messages" else "openai"

    @property
    def path(self):
        return {"responses": "/v1/responses", "chat_completions": "/v1/chat/completions",
                "messages": "/v1/messages"}[self.protocol]

    @property
    def supplier_path(self):
        # The stock Anthropic API-key gateway appends this query to its supplier URL.
        return self.path + ("?beta=true" if self.protocol == "messages" and not self.managed else "")


LEGACY = Product("gpt-6-astra", "responses", (11, 22), legacy=True)
RESPONSES = Product("gpt-4.1", "responses", (111, 122))
CHAT = Product("gpt-4o-mini", "chat_completions", (211, 222))
MESSAGES = Product("claude-sonnet-4-5", "messages", (311, 322))
PLAIN = Product("gpt-4.1-mini", "responses", (411,), managed=False)
PLAIN_CHAT = Product("gpt-4o", "chat_completions", (511,), managed=False)
PLAIN_MESSAGES = Product("claude-3-5-haiku-20241022", "messages", (611,), managed=False)
PRODUCTS = (LEGACY, RESPONSES, CHAT, MESSAGES, PLAIN, PLAIN_CHAT, PLAIN_MESSAGES)


def credential(supplier_id):
    secret = os.environ["FIXTURE_SECRET"].encode()
    return "sk-" + hmac.new(secret, f"supplier-{supplier_id}".encode(), hashlib.sha256).hexdigest()
