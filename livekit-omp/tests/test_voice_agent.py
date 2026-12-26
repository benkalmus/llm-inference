from __future__ import annotations

import asyncio
import unittest

from livekit_omp.agent import VoiceAgent
from livekit_omp.worker_client import WorkerError


class FakeContext:
    def __init__(self) -> None:
        self.updates: list[str] = []

    async def update(self, message: str) -> None:
        self.updates.append(message)


class FakeWorker:
    def __init__(self) -> None:
        self.created: list[tuple[str, str]] = []
        self.cancelled: list[str] = []
        self.steered: list[tuple[str, str]] = []
        self.wait_started = asyncio.Event()
        self.release = asyncio.Event()
        self.cancelled_event = asyncio.Event()
        self.result = "zebra"
        self.steer_result = True

    async def create_task(self, chat_id: str, prompt: str) -> str:
        self.created.append((chat_id, prompt))
        return "task-1"

    async def wait_task(self, task_id: str) -> str:
        self.wait_started.set()
        await self.release.wait()
        if self.cancelled_event.is_set():
            raise WorkerError(f"task {task_id} is cancelled")
        return self.result

    async def cancel_task(self, task_id: str) -> dict:
        self.cancelled.append(task_id)
        self.cancelled_event.set()
        self.release.set()
        return {"task_id": task_id, "state": "cancelled"}

    async def steer_task(self, task_id: str, message: str) -> bool:
        self.steered.append((task_id, message))
        return self.steer_result


class VoiceAgentToolTests(unittest.IsolatedAsyncioTestCase):
    async def test_omp_task_runs_with_chat_id_and_clears_active(self) -> None:
        worker = FakeWorker()
        ctx = FakeContext()
        agent = VoiceAgent("chat-1", worker)  # type: ignore[arg-type]

        runner = asyncio.create_task(agent.omp_task(ctx, "run tests"))
        await worker.wait_started.wait()
        worker.release.set()
        result = await runner

        self.assertEqual(result, "zebra")
        self.assertEqual(worker.created, [("chat-1", "run tests")])
        self.assertEqual(ctx.updates, ["Started background task: run tests"])
        self.assertIsNone(agent._active_task_id)

    async def test_cancel_omp_task_cancels_active_task(self) -> None:
        worker = FakeWorker()
        ctx = FakeContext()
        agent = VoiceAgent("chat-1", worker)  # type: ignore[arg-type]
        runner = asyncio.create_task(agent.omp_task(ctx, "wait"))
        await worker.wait_started.wait()

        message = await agent.cancel_omp_task(ctx)
        result = await runner

        self.assertEqual(message, "Cancelled the background task.")
        self.assertEqual(worker.cancelled, ["task-1"])
        self.assertIn("cancelled", result.lower())
        self.assertIsNone(agent._active_task_id)

    async def test_steer_omp_task_forwards_guidance(self) -> None:
        worker = FakeWorker()
        ctx = FakeContext()
        agent = VoiceAgent("chat-1", worker)  # type: ignore[arg-type]
        runner = asyncio.create_task(agent.omp_task(ctx, "search"))
        await worker.wait_started.wait()

        message = await agent.steer_omp_task(ctx, "focus on python")
        worker.release.set()
        await runner

        self.assertEqual(message, "Sent that guidance to the background task.")
        self.assertEqual(worker.steered, [("task-1", "focus on python")])

    async def test_tools_report_no_active_task(self) -> None:
        agent = VoiceAgent("chat-1", FakeWorker())  # type: ignore[arg-type]
        ctx = FakeContext()

        self.assertEqual(await agent.cancel_omp_task(ctx), "There is no running background task.")
        self.assertEqual(await agent.steer_omp_task(ctx, "hurry"), "There is no running background task.")


if __name__ == "__main__":
    unittest.main()
