"""The job queue's HTTP API (project 2): add jobs, take them, and say how they went."""

import aiohttp


class QueueError(Exception):
    """The queue said no, or couldn't be reached (status 0). code is the problem's code, for programs to look at."""

    def __init__(self, status: int, code: str, detail: str):
        super().__init__(f"queue: {status} {code}: {detail}")
        self.status, self.code = status, code


class LeaseLost(QueueError):
    """This attempt is over: the job may belong to another worker now. Stop working on it."""


class QueueClient:
    """Use it as `async with QueueClient(...) as q:`. A producer needs only the producer token, a worker only the worker token."""

    def __init__(self, url: str, producer_token: str = "", worker_token: str = "", queue: str = "rag", worker: str = "rag"):
        self.url, self.queue, self.worker = url.rstrip("/"), queue, worker
        self.producer, self.worker_token = producer_token, worker_token
        self.session: aiohttp.ClientSession | None = None

    async def __aenter__(self) -> "QueueClient":
        self.session = aiohttp.ClientSession()
        return self

    async def __aexit__(self, *_) -> None:
        await self.session.close()

    async def add(self, kind: str, payload: dict, unique_key: str) -> dict:
        """Returns the job: the new one, or the one that already has this key and payload."""
        return await self._post(
            "/v1/jobs", self.producer, {"queue": self.queue, "kind": kind, "payload": payload, "unique_key": unique_key}
        )

    async def lease(self, max: int = 1, wait_seconds: int = 20) -> list[dict]:
        """Takes up to max jobs, waiting up to wait_seconds (at most 20) for one to come. Each: {token, lease_seconds, job}."""
        body = {"queue": self.queue, "worker": self.worker, "max": max, "wait_seconds": wait_seconds}
        return (await self._post("/v1/leases", self.worker_token, body, timeout=wait_seconds + 10))["leases"]

    async def renew(self, token: str) -> int:
        """Returns how many seconds the lease lasts now."""
        return (await self._post(f"/v1/leases/{token}/renew", self.worker_token))["lease_seconds"]

    async def complete(self, token: str) -> None:
        await self._post(f"/v1/leases/{token}/complete", self.worker_token)

    async def fail(self, token: str, error: str, for_good: bool = False) -> None:
        """for_good: a retry wouldn't help, so the job goes straight to the dead."""
        await self._post(f"/v1/leases/{token}/fail", self.worker_token, {"error": error, "for_good": for_good})

    async def _post(self, path: str, token: str, body: dict | None = None, timeout: float = 10) -> dict:
        try:
            async with self.session.post(
                self.url + path,
                json=body,
                headers={"Authorization": f"Bearer {token}"},
                timeout=aiohttp.ClientTimeout(total=timeout),
                allow_redirects=False,  # a redirected POST becomes a GET, whose 200 would look like success
            ) as resp:
                if 200 <= resp.status < 300:
                    return await resp.json()
                try:
                    problem = await resp.json(content_type=None)
                except ValueError:
                    problem = {}
                error = LeaseLost if problem.get("code") == "lease_lost" else QueueError
                raise error(resp.status, problem.get("code", ""), problem.get("detail", ""))
        except (aiohttp.ClientError, TimeoutError) as e:
            raise QueueError(0, "unreachable", repr(e)) from e
