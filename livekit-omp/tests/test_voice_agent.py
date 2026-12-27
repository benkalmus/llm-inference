from __future__ import annotations

import asyncio
import socket
import tempfile
import unittest
from pathlib import Path

from livekit_omp.agent import OverlapRouter, VoiceAgent, is_stop_command, trim_chat_ctx
from livekit_omp.echo_guard import EchoGuard
from livekit_omp.worker_client import WorkerClient, WorkerError


class FakeItem:
    def __init__(self, role: str, text: str) -> None:
        self.role = role
        self.text_content = text


class FakeChatCtx:
    def __init__(self, items: list) -> None:
        self.items = items


class FakeToolItem:
    """A function call or output: no role attribute, like the real ChatContext items."""

    def __init__(self, kind: str) -> None:
        self.kind = kind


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
        self.new_session_calls: list[str] = []
        self.switch_calls: list[tuple[str, str]] = []
        self.swap_calls: list[tuple[str, str]] = []
        self.switch_result = True
        self.swap_result = True
        self.tasks: dict[str, dict] = {}
        self.latest_task_result: dict = {}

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

    async def new_session(self, chat_id: str) -> str:
        self.new_session_calls.append(chat_id)
        return "fresh-uuid"

    async def switch_session(self, chat_id: str, session_id: str) -> bool:
        self.switch_calls.append((chat_id, session_id))
        return self.switch_result

    async def swap_session(self, chat_id_a: str, chat_id_b: str) -> bool:
        self.swap_calls.append((chat_id_a, chat_id_b))
        return self.swap_result

    async def sessions(self) -> dict[str, str]:
        return {"chat-1": "sess-1"}

    async def get_task(self, task_id: str) -> dict:
        task = self.tasks.get(task_id)
        if task is None:
            raise WorkerError(f"task {task_id} not found")
        return task

    async def latest_task(self, chat_id: str) -> dict:
        return self.latest_task_result


class TestTrimChatCtx(unittest.TestCase):
    def test_no_trim_under_bound(self):
        ctx = FakeChatCtx([FakeItem("user", "a"), FakeItem("assistant", "b")])
        self.assertEqual(trim_chat_ctx(ctx, 5), 0)
        self.assertEqual(len(ctx.items), 2)

    def test_drops_oldest_conversation_items(self):
        items = [FakeItem("user", str(i)) for i in range(10)]
        ctx = FakeChatCtx(items)
        dropped = trim_chat_ctx(ctx, 4)
        self.assertEqual(dropped, 6)
        self.assertEqual(len(ctx.items), 4)
        self.assertEqual([i.text_content for i in ctx.items], ["6", "7", "8", "9"])

    def test_preserves_leading_system_items(self):
        items = [FakeItem("system", "rules")] + [FakeItem("user", str(i)) for i in range(8)]
        ctx = FakeChatCtx(items)
        dropped = trim_chat_ctx(ctx, 3)
        self.assertEqual(dropped, 5)
        self.assertEqual(ctx.items[0].role, "system")
        self.assertEqual(len(ctx.items), 4)
        self.assertEqual([i.text_content for i in ctx.items[1:]], ["5", "6", "7"])

    def test_cut_advances_past_orphaned_tool_items(self):
        # The naive cut would land on the function call, orphaning it from its
        # output; the trim must advance to the next real turn instead.
        items = [
            FakeItem("user", "u0"),
            FakeItem("assistant", "a0"),
            FakeItem("user", "u1"),
            FakeToolItem("call"),
            FakeToolItem("output"),
            FakeItem("assistant", "a1"),
        ]
        ctx = FakeChatCtx(items)
        dropped = trim_chat_ctx(ctx, 3)
        self.assertEqual(dropped, 5)
        self.assertEqual(len(ctx.items), 1)
        self.assertEqual(ctx.items[0].role, "assistant")
        self.assertEqual(ctx.items[0].text_content, "a1")


class FakeTTS:
    def __init__(self) -> None:
        self.voice = "ryan"
        self.updates: list[str] = []

    def update_options(self, *, voice=None) -> None:
        if voice is not None:
            self.voice = voice
            self.updates.append(voice)


class VoiceSetVoiceTests(unittest.IsolatedAsyncioTestCase):
    async def test_sets_voice_updates_tts_and_persists(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            state = Path(tmp) / "voice"
            tts = FakeTTS()
            agent = VoiceAgent("chat-1", FakeWorker(), tts=tts, voice_state_path=str(state))  # type: ignore[arg-type]
            result = await agent.omp_set_voice(FakeContext(), "serena")
            self.assertEqual(tts.voice, "serena")
            self.assertEqual(state.read_text(), "serena")
            self.assertIn("serena", result)

    async def test_rejects_unknown_voice(self) -> None:
        tts = FakeTTS()
        agent = VoiceAgent("chat-1", FakeWorker(), tts=tts)  # type: ignore[arg-type]
        result = await agent.omp_set_voice(FakeContext(), "notavoice")
        self.assertEqual(tts.updates, [])
        self.assertIn("do not know", result)

    async def test_rejects_empty_voice(self) -> None:
        tts = FakeTTS()
        agent = VoiceAgent("chat-1", FakeWorker(), tts=tts)  # type: ignore[arg-type]
        result = await agent.omp_set_voice(FakeContext(), "  ")
        self.assertEqual(tts.updates, [])
        self.assertIn("which voice", result)


class VoiceAgentToolTests(unittest.IsolatedAsyncioTestCase):
    async def test_omp_task_returns_immediately_and_tracks_active(self) -> None:
        worker = FakeWorker()
        ctx = FakeContext()
        agent = VoiceAgent("chat-1", worker)  # type: ignore[arg-type]

        result = await agent.omp_task(ctx, "run tests")

        self.assertEqual(result, "The task is running.")
        self.assertEqual(worker.created, [("chat-1", "run tests")])
        self.assertEqual(ctx.updates, ["Started background task: run tests"])
        self.assertEqual(agent._active_task_id, "task-1")

    async def test_cancel_omp_task_cancels_active_task(self) -> None:
        worker = FakeWorker()
        ctx = FakeContext()
        agent = VoiceAgent("chat-1", worker)  # type: ignore[arg-type]
        result = await agent.omp_task(ctx, "wait")

        self.assertEqual(result, "The task is running.")
        self.assertEqual(agent._active_task_id, "task-1")

        message = await agent.cancel_omp_task(ctx)

        self.assertEqual(message, "Cancelled the background task.")
        self.assertEqual(worker.cancelled, ["task-1"])
        self.assertIsNone(agent._active_task_id)

    async def test_steer_omp_task_forwards_guidance(self) -> None:
        worker = FakeWorker()
        ctx = FakeContext()
        agent = VoiceAgent("chat-1", worker)  # type: ignore[arg-type]
        await agent.omp_task(ctx, "search")

        message = await agent.steer_omp_task(ctx, "focus on python")

        self.assertEqual(message, "Sent that guidance to the background task.")
        self.assertEqual(worker.steered, [("task-1", "focus on python")])

    async def test_tools_report_no_active_task(self) -> None:
        agent = VoiceAgent("chat-1", FakeWorker())  # type: ignore[arg-type]
        ctx = FakeContext()

        self.assertEqual(await agent.cancel_omp_task(ctx), "There is no running background task.")
        self.assertEqual(await agent.steer_omp_task(ctx, "hurry"), "There is no running background task.")

    async def test_omp_status_reports_active_task(self) -> None:
        worker = FakeWorker()
        worker.tasks["task-1"] = {"state": "completed", "result": "zebra"}
        agent = VoiceAgent("chat-1", worker)  # type: ignore[arg-type]
        agent._active_task_id = "task-1"

        self.assertEqual(
            await agent.omp_status(FakeContext()),
            "The background task finished. zebra",
        )

    async def test_omp_status_falls_back_to_latest_when_no_active_id(self) -> None:
        worker = FakeWorker()
        worker.latest_task_result = {"state": "completed", "result": "zebra"}
        agent = VoiceAgent("chat-1", worker)  # type: ignore[arg-type]
        agent._active_task_id = None

        self.assertEqual(
            await agent.omp_status(FakeContext()),
            "The background task finished. zebra",
        )

    async def test_omp_status_reports_running_via_latest(self) -> None:
        worker = FakeWorker()
        worker.latest_task_result = {"state": "running"}
        agent = VoiceAgent("chat-1", worker)  # type: ignore[arg-type]
        agent._active_task_id = None

        self.assertEqual(
            await agent.omp_status(FakeContext()),
            "The background task is still running.",
        )

    async def test_omp_status_reports_failed_via_latest(self) -> None:
        worker = FakeWorker()
        worker.latest_task_result = {"state": "failed", "error": "boom"}
        agent = VoiceAgent("chat-1", worker)  # type: ignore[arg-type]
        agent._active_task_id = None

        self.assertEqual(
            await agent.omp_status(FakeContext()),
            "The background task failed. boom",
        )

    async def test_omp_status_reports_no_task_when_latest_empty(self) -> None:
        worker = FakeWorker()
        worker.latest_task_result = {}
        agent = VoiceAgent("chat-1", worker)  # type: ignore[arg-type]
        agent._active_task_id = None

        self.assertEqual(
            await agent.omp_status(FakeContext()),
            "There is no background task running right now.",
        )

    async def test_omp_new_session_mints_for_current_chat(self) -> None:
        worker = FakeWorker()
        agent = VoiceAgent("chat-1", worker)  # type: ignore[arg-type]
        result = await agent.omp_new_session(FakeContext())
        self.assertEqual(worker.new_session_calls, ["chat-1"])
        self.assertIn("fresh-uuid", result)

    async def test_omp_switch_session_forwards_target(self) -> None:
        worker = FakeWorker()
        agent = VoiceAgent("chat-1", worker)  # type: ignore[arg-type]
        result = await agent.omp_switch_session(FakeContext(), "sess-9")
        self.assertEqual(worker.switch_calls, [("chat-1", "sess-9")])
        self.assertIn("sess-9", result)

    async def test_omp_switch_session_rejects_empty(self) -> None:
        worker = FakeWorker()
        agent = VoiceAgent("chat-1", worker)  # type: ignore[arg-type]
        result = await agent.omp_switch_session(FakeContext(), "   ")
        self.assertEqual(worker.switch_calls, [])
        self.assertIn("which session id", result)

    async def test_omp_swap_session_forwards_pair(self) -> None:
        worker = FakeWorker()
        agent = VoiceAgent("chat-1", worker)  # type: ignore[arg-type]
        result = await agent.omp_swap_session(FakeContext(), "chat-2")
        self.assertEqual(worker.swap_calls, [("chat-1", "chat-2")])
        self.assertIn("chat-2", result)


class FakeSession:
    def __init__(self) -> None:
        self.handlers: dict[str, list] = {}
        self.interrupted: list[bool] = []
        self.idle_waits = 0
        self.replies = 0

    def on(self, event: str, callback) -> None:
        self.handlers.setdefault(event, []).append(callback)

    async def interrupt(self, *, force: bool = False) -> None:
        self.interrupted.append(force)

    async def wait_for_idle(self) -> None:
        self.idle_waits += 1

    async def generate_reply(self) -> None:
        self.replies += 1

    def emit(self, event: str, payload) -> None:
        for callback in self.handlers.get(event, []):
            callback(payload)


class FakeAgent:
    def __init__(self) -> None:
        self._active_task_id: str | None = None
        self.chat_ctx = type("Ctx", (), {"items": []})()


class StopCommandTests(unittest.TestCase):
    def test_stop_commands(self) -> None:
        tests = [
            ("stop", True),
            ("Stop that now.", True),
            ("never mind", True),
            ("hold on tight buddy", True),
            ("stopwatch", False),
            ("don't cancel that", False),
            ("so we should stop there for now", False),
            ("", False),
            ("hold on tight buddy extra word", False),
        ]
        for text, want in tests:
            with self.subTest(text=text):
                self.assertEqual(is_stop_command(text), want)


class OverlapRouterTests(unittest.IsolatedAsyncioTestCase):
    def make_router(self) -> tuple[FakeSession, FakeAgent, FakeWorker, OverlapRouter]:
        session = FakeSession()
        agent = FakeAgent()
        worker = FakeWorker()
        router = OverlapRouter(session, agent, worker, EchoGuard(is_stop_command))  # type: ignore[arg-type]
        return session, agent, worker, router

    async def test_stop_keyword_forces_interrupt(self) -> None:
        session, _agent, _worker, router = self.make_router()
        session.emit("agent_state_changed", type("E", (), {"new_state": "speaking"})())
        session.emit("user_input_transcribed", type("E", (), {"is_final": True, "transcript": "stop that"})())
        await asyncio.sleep(0)
        self.assertEqual(session.interrupted, [True])

    async def test_steer_when_task_active(self) -> None:
        session, agent, worker, _router = self.make_router()
        agent._active_task_id = "task-1"
        session.emit("agent_state_changed", type("E", (), {"new_state": "speaking"})())
        session.emit("user_input_transcribed", type("E", (), {"is_final": True, "transcript": "focus on python"})())
        await asyncio.sleep(0)
        self.assertEqual(worker.steered, [("task-1", "focus on python")])
        self.assertEqual(session.interrupted, [])

    async def test_topic_change_during_task_interrupts(self) -> None:
        session, agent, worker, router = self.make_router()
        agent._active_task_id = "task-1"
        session.emit("agent_state_changed", type("E", (), {"new_state": "speaking"})())
        session.emit(
            "user_input_transcribed",
            type("E", (), {"is_final": True, "transcript": "actually tell me about the weather"})(),
        )
        await asyncio.sleep(0)
        self.assertEqual(session.interrupted, [True])
        self.assertEqual(worker.steered, [])
        self.assertEqual(router._pending_asides, ["actually tell me about the weather"])

    async def test_rejected_steer_falls_back_to_aside(self) -> None:
        session, agent, worker, router = self.make_router()
        agent._active_task_id = "task-1"
        worker.steer_result = False
        session.emit("agent_state_changed", type("E", (), {"new_state": "speaking"})())
        session.emit("user_input_transcribed", type("E", (), {"is_final": True, "transcript": "focus on python"})())
        await asyncio.sleep(0)
        self.assertEqual(router._pending_asides, ["focus on python"])

    async def test_aside_flushes_once_after_idle(self) -> None:
        session, _agent, _worker, router = self.make_router()
        session.emit("agent_state_changed", type("E", (), {"new_state": "speaking"})())
        session.emit("user_input_transcribed", type("E", (), {"is_final": True, "transcript": "also check the log"})())
        await asyncio.sleep(0)
        item = FakeItem("user", "also check the log")
        router._agent.chat_ctx.items = [item]
        session.emit("conversation_item_added", type("E", (), {"item": item})())
        await asyncio.sleep(0)
        self.assertEqual(session.idle_waits, 1)
        self.assertEqual(session.replies, 1)
        self.assertEqual(router._pending_asides, [])

    async def test_backchannel_does_not_queue_aside(self) -> None:
        session, _agent, _worker, router = self.make_router()
        session.emit("agent_state_changed", type("E", (), {"new_state": "speaking"})())
        session.emit("user_input_transcribed", type("E", (), {"is_final": True, "transcript": "uh-huh"})())
        await asyncio.sleep(0)
        self.assertEqual(router._pending_asides, [])
        self.assertEqual(session.interrupted, [])

    async def test_topic_change_interrupts(self) -> None:
        session, _agent, _worker, router = self.make_router()
        session.emit("agent_state_changed", type("E", (), {"new_state": "speaking"})())
        session.emit(
            "user_input_transcribed",
            type("E", (), {"is_final": True, "transcript": "actually tell me about the weather"})(),
        )
        await asyncio.sleep(0)
        self.assertEqual(session.interrupted, [True])
        self.assertEqual(router._pending_asides, ["actually tell me about the weather"])

    async def test_overflow_drops_oldest_aside(self) -> None:
        # The router flushes each aside as soon as it is queued, so overflow is
        # exercised at the queue itself rather than through the transcript event.
        _session, _agent, _worker, router = self.make_router()
        for text in ("first aside text", "second aside text", "third aside text", "fourth aside text"):
            router._queue_aside(text)
        self.assertEqual(router._pending_asides, ["second aside text", "third aside text", "fourth aside text"])


class EchoGuardTests(unittest.TestCase):
    def test_full_echo_is_dropped(self) -> None:
        guard = EchoGuard(is_stop_command)
        guard.set_reference("The answer is four.")
        self.assertEqual(guard.classify("The answer is four."), ("echo", ""))
        self.assertEqual(guard.classify("answer is four"), ("echo", ""))

    def test_mixed_echo_keeps_remainder(self) -> None:
        guard = EchoGuard(is_stop_command)
        guard.set_reference("The answer is four.")
        kind, remainder = guard.classify("The answer is four but also tell me why")
        self.assertEqual(kind, "mixed")
        self.assertEqual(remainder, "but also tell me why")

    def test_clean_transcript_passes_through(self) -> None:
        guard = EchoGuard(is_stop_command)
        guard.set_reference("The answer is four.")
        self.assertEqual(guard.classify("What is the weather today"), ("clean", ""))

    def test_empty_reference_passes_through(self) -> None:
        guard = EchoGuard(is_stop_command)
        self.assertEqual(guard.classify("hello there"), ("clean", ""))


class WorkerClientConnectionTests(unittest.IsolatedAsyncioTestCase):
    async def test_connection_error_is_wrapped_as_worker_error(self) -> None:
        # A worker blip (connection refused) must surface as WorkerError, not a
        # raw aiohttp ClientConnectorError, so callers guarding on WorkerError
        # (the entrypoint seed, omp_status) survive instead of crashing the job.
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]
        client = WorkerClient(f"http://127.0.0.1:{port}")
        try:
            with self.assertRaises(WorkerError):
                await client.voice_turns("chat-1")
        finally:
            await client.close()


if __name__ == "__main__":
    unittest.main()
