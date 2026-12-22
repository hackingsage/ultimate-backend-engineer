"""What the parts tell each other."""

from dataclasses import dataclass


@dataclass(frozen=True)
class Claim:
    """One delivery that a deliverer may make now."""

    delivery_id: int
    endpoint_id: str
    account: str
    url: str
    versions: list[int]  # of the secret, newest first: two of them for a day after a rotation
    entry: int
    body: str  # the ledger's event, as JSON
    time: str  # the event's own time, RFC 3339
    replay: bool
    token: str  # the lease; a report with an old one changes nothing
    left: float  # seconds until the lease ends


@dataclass(frozen=True)
class Ping:
    endpoint_id: str
    url: str
    versions: list[int]
    number: int  # the endpoint's pings when it was handed out; a report for an older one changes nothing


@dataclass(frozen=True)
class Result:
    ok: bool
    status: int | None  # None: no answer
    error: str | None  # our words, fit for the customer to see
    milliseconds: int
    retry_after: float | None = None  # seconds, if the server asked for it
