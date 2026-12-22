import asyncio
import unittest

from rag.gate import Busy, Gate


class GateTest(unittest.IsolatedAsyncioTestCase):
    async def test_two_run_eight_wait_the_rest_refused_at_once(self):
        gate = Gate(running=2, waiting=8)
        release = asyncio.Event()

        async def ask():
            async with gate.place():
                await release.wait()

        tasks = [asyncio.create_task(ask()) for _ in range(10)]
        await asyncio.sleep(0.01)
        self.assertEqual((gate.running, gate.waiting), (2, 8))

        # The eleventh is refused without waiting at all: no await happens before Busy.
        with self.assertRaises(Busy):
            async with asyncio.timeout(0.05):
                async with gate.place():
                    pass
        self.assertEqual(gate.refused, 1)

        release.set()
        await asyncio.gather(*tasks)
        self.assertEqual((gate.running, gate.waiting), (0, 0))

    async def test_a_cancelled_waiter_frees_its_place(self):
        gate = Gate(running=1, waiting=1)
        release = asyncio.Event()

        async def ask():
            async with gate.place():
                await release.wait()

        first = asyncio.create_task(ask())
        second = asyncio.create_task(ask())
        await asyncio.sleep(0.01)
        self.assertEqual((gate.running, gate.waiting), (1, 1))
        second.cancel()
        await asyncio.sleep(0.01)
        self.assertEqual(gate.waiting, 0)
        third = asyncio.create_task(ask())  # its place is free again
        await asyncio.sleep(0.01)
        self.assertEqual(gate.waiting, 1)
        release.set()
        await asyncio.gather(first, third)
        self.assertEqual((gate.running, gate.waiting, gate.refused), (0, 0, 0))

    async def test_an_error_inside_frees_the_running_place(self):
        gate = Gate(running=1, waiting=0)
        with self.assertRaises(ValueError):
            async with gate.place():
                raise ValueError
        async with gate.place():
            self.assertEqual(gate.running, 1)
