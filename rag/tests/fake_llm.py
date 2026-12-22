"""A stand-in for the inference engine: its POST /v1/chat/completions, streamed the way it streams, and scriptable.

It runs in the test's own event loop, so a test can read its counters and hold it with an Event.
"""

import asyncio
import json
from aiohttp import web


class FakeLLM:
    def __init__(self):
        # What it does: change these in a test.
        self.tokens = ["Paris", " is", " the", " capital", " [1]", "."]
        self.first_delay = 0.0  # seconds before the first token
        self.token_delay = 0.0  # seconds between tokens
        self.busy = 0  # answer 429 this many times first
        self.retry_after = "1"
        self.hang = False  # send nothing after the headers, ever
        self.garbage = False  # send a line that isn't JSON
        self.hold: asyncio.Event | None = None  # if set, wait for it before the first token
        # What it saw.
        self.requests: list[dict] = []
        self.active = 0
        self.max_active = 0
        self.disconnects = 0
        self.url = ""
        self._runner: web.AppRunner | None = None

    async def start(self) -> str:
        app = web.Application()
        app.router.add_post("/v1/chat/completions", self._chat)
        # handler_cancellation: so that a sleeping handler notices when the client hangs up, as the real engine does.
        self._runner = web.AppRunner(app, handler_cancellation=True)
        await self._runner.setup()
        site = web.TCPSite(self._runner, "127.0.0.1", 0)
        await site.start()
        host, port = self._runner.addresses[0][:2]
        self.url = f"http://{host}:{port}"
        return self.url

    async def close(self):
        if self._runner:
            await self._runner.cleanup()

    async def _chat(self, request: web.Request) -> web.StreamResponse:
        self.requests.append(await request.json())
        if self.busy > 0:
            self.busy -= 1
            return web.json_response(
                {"error": {"message": "server busy: request queue is full", "code": 429}},
                status=429,
                headers={"Retry-After": self.retry_after},
            )
        resp = web.StreamResponse(headers={"Content-Type": "text/event-stream", "Cache-Control": "no-cache"})
        await resp.prepare(request)
        self.active += 1
        self.max_active = max(self.max_active, self.active)
        try:
            await self._send(resp, {"role": "assistant"})
            if self.hold:
                await self.hold.wait()
            await asyncio.sleep(self.first_delay)
            if self.hang:
                await asyncio.sleep(3600)
            if self.garbage:
                await resp.write(b"data: {not json\n\n")
                return resp
            for i, token in enumerate(self.tokens):
                if i:
                    await asyncio.sleep(self.token_delay)
                await self._send(resp, {"content": token})
            await self._send(resp, {}, finish="stop")
            await resp.write(b"data: [DONE]\n\n")
            return resp
        except (asyncio.CancelledError, ConnectionResetError):
            self.disconnects += 1
            raise
        finally:
            self.active -= 1

    async def _send(self, resp: web.StreamResponse, delta: dict, finish: str | None = None):
        chunk = {"object": "chat.completion.chunk", "choices": [{"index": 0, "delta": delta, "finish_reason": finish}]}
        await resp.write(b"data: " + json.dumps(chunk).encode() + b"\n\n")
