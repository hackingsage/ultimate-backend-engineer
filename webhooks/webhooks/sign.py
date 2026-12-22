"""Secrets and signatures, for both sides. The format is Standard Webhooks: https://www.standardwebhooks.com/"""

import base64
import hmac
from collections.abc import Mapping


class BadSignature(Exception):
    """The call isn't from who it says, or it's too old. The text is for the receiver's own log."""


# ANCHOR: secret
def secret(master: bytes, endpoint_id: str, version: int) -> str:
    """An endpoint's secret, computed again whenever it's needed. Always pass the id as the database writes it."""
    # The version is a number and has no dot. So the last dot is always the one between them, and no two endpoints get the same text.
    mac = hmac.digest(master, f"{endpoint_id}.{version:d}".encode(), "sha256")
    return "whsec_" + base64.b64encode(mac).decode()


def key(secret: str) -> bytes:
    """What is inside whsec_... Raises ValueError if that can't be a secret."""
    raw = base64.b64decode(secret.removeprefix("whsec_"), validate=True)
    if not raw:
        raise ValueError("the secret is empty")  # anybody can sign with an empty key
    return raw
# ANCHOR_END: secret


# ANCHOR: sign
def _signature(secret: str, id: str, timestamp: str, body: bytes) -> str:
    mac = hmac.digest(key(secret), f"{id}.{timestamp}.".encode() + body, "sha256")
    return "v1," + base64.b64encode(mac).decode()


def headers(id: str, now: int, body: bytes, secrets: list[str]) -> dict[str, str]:
    """The headers of a call. With two secrets, during a rotation, it carries a signature for each."""
    if not id.isascii() or "." in id:
        raise ValueError("a webhook-id is ASCII without dots")  # a dot could move the border between the id and the time
    timestamp = str(int(now))
    return {
        "webhook-id": id,
        "webhook-timestamp": timestamp,
        "webhook-signature": " ".join(_signature(s, id, timestamp, body) for s in secrets),
    }
# ANCHOR_END: sign


# ANCHOR: verify
def verify(headers: Mapping[str, str], body: bytes, secret: str, now: int, tolerance: int = 300) -> str:
    """Returns the call's id, or raises BadSignature. body must be the exact bytes that came, not JSON that was read and written again."""
    id = headers.get("webhook-id", "")
    timestamp = headers.get("webhook-timestamp", "")
    # Everything in here may have been written by an attacker, so it's looked at before it's used.
    if not id or not id.isascii() or "." in id:
        raise BadSignature("no usable webhook-id")
    if not (timestamp.isascii() and timestamp.isdigit() and len(timestamp) <= 12):
        raise BadSignature("no usable webhook-timestamp")
    if abs(now - int(timestamp)) > tolerance:
        raise BadSignature("the call is too old, or a clock is wrong")
    expected = _signature(secret, id, timestamp, body).encode()
    for given in headers.get("webhook-signature", "").split(" "):
        # compare_digest takes equally long wherever the first difference is. == would tell an attacker how much is right already.
        if hmac.compare_digest(given.encode(errors="replace"), expected):
            return id
    raise BadSignature("no signature fits")
# ANCHOR_END: verify
