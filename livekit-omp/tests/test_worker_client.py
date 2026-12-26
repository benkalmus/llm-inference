from __future__ import annotations

import asyncio
import unittest
from typing import Any

from aiohttp import web

from livekit_omp.worker_client import WorkerClient, WorkerError


class WorkerServer:
    def __init__(self) -> None:
        self.tasks: dict[str, dict[str, Any]] = {}
        self.cancelled: list[str] = []
        self.steered: list[tuple[str, str]] = []
        self.next_id = 0

    async def create(self, request: web.Request) -> web.Response:
        payload = await request.json()
        self.next_id += 1
        task_id = f"task-{self.next_id}"
        task = {
            "task_id": task_id,
            "chat_id": payload["chat_id"],
            "prompt": payload["prompt"],
            "state": "queued",
            "result": "",
            "error": "",
        }
        self.tasks[task_id] = task
        return web.json_response(task, status=202)

    async def get(self, request: web.Request) -> web.Response:
        task_id = request.match_info["task_id"]
        task = self.tasks.get(task_id)
        if task is None:
            return web.json_response({"error": "not found"}, status=404)
        if task["state"] == "queued":
            task["state"] = "running"
        elif task["state"] == "running" and task["prompt"] != "slow":
            task["state"] = "completed"
            task["result"] = f"done:{task['prompt']}"
        return web.json_response(task)

    async def cancel(self, request: web.Request) -> web.Response:
        task_id = request.match_info["task_id"]
        task = self.tasks.get(task_id)
        if task is None:
            return web.json_response({"error": "not found"}, status=404)
        task["state"] = "cancelled"
        self.cancelled.append(task_id)
        return web.json_response(task)

    async def steer(self, request: web.Request) -> web.Response:
        task_id = request.match_info["task_id"]
        payload = await request.json()
        self.steered.append((task_id, payload["message"]))
        return web.json_response({"accepted": True})


class WorkerClientTests(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self) -> None:
        self.server = WorkerServer()
        app = web.Application()
        app.router.add_post("/v1/tasks", self.server.create)
        app.router.add_get("/v1/tasks/{task_id}", self.server.get)
        app.router.add_post("/v1/tasks/{task_id}/cancel", self.server.cancel)
        app.router.add_post("/v1/tasks/{task_id}/steer", self.server.steer)
        self.runner = web.AppRunner(app)
        await self.runner.setup()
        self.site = web.TCPSite(self.runner, "127.0.0.1", 0)
        await self.site.start()
        port = self.runner.addresses[0][1]
        self.client = WorkerClient(f"http://127.0.0.1:{port}", poll_interval=0.01)

    async def asyncTearDown(self) -> None:
        await self.client.close()
        await self.runner.cleanup()

    async def test_run_task_returns_result(self) -> None:
        result = await self.client.run_task("chat-a", "hello")

        self.assertEqual(result, "done:hello")
        self.assertEqual(self.server.tasks["task-1"]["chat_id"], "chat-a")

    async def test_run_task_cancels_worker_on_cancellation(self) -> None:
        running = asyncio.create_task(self.client.run_task("chat-a", "slow"))
        deadline = asyncio.get_running_loop().time() + 1.0
        while not self.server.tasks and asyncio.get_running_loop().time() < deadline:
            await asyncio.sleep(0.01)
        self.assertIn("task-1", self.server.tasks)

        running.cancel()
        with self.assertRaises(asyncio.CancelledError):
            await running

        self.assertEqual(self.server.cancelled, ["task-1"])

    async def test_steer_task_reports_acceptance(self) -> None:
        task_id = await self.client.create_task("chat-a", "slow")

        accepted = await self.client.steer_task(task_id, "focus on tests")

        self.assertTrue(accepted)
        self.assertEqual(self.server.steered, [(task_id, "focus on tests")])

    async def test_failed_task_raises_worker_error(self) -> None:
        task_id = await self.client.create_task("chat-a", "slow")
        self.server.tasks[task_id]["state"] = "failed"
        self.server.tasks[task_id]["error"] = "boom"

        with self.assertRaisesRegex(WorkerError, "boom"):
            await self.client.wait_task(task_id)


if __name__ == "__main__":
    unittest.main()
