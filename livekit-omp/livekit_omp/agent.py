from __future__ import annotations

import asyncio
import json
import logging
import re

from livekit.agents import (
    Agent,
    AgentSession,
    JobContext,
    RunContext,
    WorkerOptions,
    cli,
    function_tool,
)
from livekit.agents.llm import ChatContext, ToolFlag
from livekit.agents.voice.room_io import RoomOptions
from livekit.plugins import openai, silero

from . import voice_memory
from .config import Settings
from .worker_client import WorkerClient, WorkerError

logger = logging.getLogger("livekit-omp")
VOICE_EVENT_TOPIC = "omp.voice"

VOICE_INSTRUCTIONS = """You are a fast, natural voice assistant with a background OMP worker on the user's machine.
Answer ordinary conversation and quick questions yourself immediately.
Use omp_task whenever the user asks you to inspect or change files, run commands, debug code, or perform work on their machine.
Before starting an omp_task, acknowledge briefly and naturally. Do not pretend the work is finished while the task is running.
Keep talking normally if the user asks something else while a background task runs.
When a background task returns a result, deliver it as a short spoken follow-up naming what it answers.
Use cancel_omp_task to stop the current background task and steer_omp_task to pass additional guidance to it.
The OMP worker keeps one persistent session per chat across reconnects. It remembers earlier tasks and messages even when this voice session's chat history is new. When the user refers to earlier work, call omp_task to ask the OMP session instead of claiming there is no prior context. Call omp_task when the user explicitly asks you to use the OMP task tool.
Keep replies short and easy to follow by ear. Do not use markdown, bullets, code formatting, or tool narration.
"""

# Overlap utterances that cut the agent off. A phrase only fires when the whole
# utterance is that phrase plus at most two extra words, so the same words
# spoken mid-sentence ("so we should stop there for now") never interrupt.
STOP_PHRASES = (
    "stop",
    "stop that",
    "stop it",
    "cancel",
    "cancel that",
    "cancel the task",
    "never mind",
    "nevermind",
    "be quiet",
    "shut up",
    "hold on",
    "enough",
)


def is_stop_command(text: str) -> bool:
    """Return whether text is a standalone stop command rather than prose containing one."""
    normalized = re.sub(r"[^a-z0-9 ]+", " ", text.lower()).strip()
    words = normalized.split()
    if not words:
        return False
    for phrase in STOP_PHRASES:
        phrase_words = phrase.split()
        if len(words) < len(phrase_words):
            continue
        if words[: len(phrase_words)] == phrase_words and len(words) <= len(phrase_words) + 2:
            return True
    return False


ASYNC_TOOL_HANDLING = {
    "async_options": {
        "reply_maybe_covered_template": (
            "New results arrived from background tool calls (call_ids: {call_ids}).\n"
            "Deliver these results to the user now, naming the question they answer.\n"
            "Never reply with an empty response, and never claim you already covered them.\n"
            "Do not repeat word for word details you have already stated."
        ),
    },
}


class VoiceAgent(Agent):
    def __init__(self, chat_id: str, worker: WorkerClient, chat_ctx: ChatContext | None = None) -> None:
        super().__init__(instructions=VOICE_INSTRUCTIONS, chat_ctx=chat_ctx)
        self.chat_id = chat_id
        self.worker = worker
        self._active_task_id: str | None = None

    @function_tool(
        flags=ToolFlag.CANCELLABLE,
        on_duplicate="reject",
        duplicate_scope="name_and_args",
    )
    async def omp_task(self, ctx: RunContext, task: str) -> str:
        """Run a task asynchronously on the user's machine with the OMP worker.

        Args:
            task: The complete task description for the OMP worker, including any relevant context from the conversation.
        """
        await ctx.update(f"Started background task: {task}")
        task_id = await self.worker.create_task(self.chat_id, task)
        self._active_task_id = task_id
        try:
            return await self.worker.wait_task(task_id)
        except WorkerError as exc:
            if "cancelled" in str(exc).lower():
                return "The background task was cancelled."
            raise
        finally:
            if self._active_task_id == task_id:
                self._active_task_id = None

    @function_tool()
    async def cancel_omp_task(self, ctx: RunContext) -> str:
        """Cancel the currently running background OMP task for this conversation."""
        task_id = self._active_task_id
        if not task_id:
            return "There is no running background task."
        await self.worker.cancel_task(task_id)
        return "Cancelled the background task."

    @function_tool()
    async def steer_omp_task(self, ctx: RunContext, message: str) -> str:
        """Send additional guidance to the currently running background OMP task.

        Args:
            message: Short additional instruction or correction for the running task.
        """
        task_id = self._active_task_id
        if not task_id:
            return "There is no running background task."
        accepted = await self.worker.steer_task(task_id, message)
        if accepted:
            return "Sent that guidance to the background task."
        return "The background task could not accept steering right now."


class OverlapRouter:
    """Routes user speech that overlaps agent speech instead of letting it interrupt."""

    MAX_ASIDES = 3

    def __init__(self, session: AgentSession, agent: "VoiceAgent", worker: WorkerClient) -> None:
        self._session = session
        self._agent = agent
        self._worker = worker
        self._agent_speaking = False
        self._pending_asides: list[str] = []
        session.on("agent_state_changed", self._on_agent_state)
        session.on("user_input_transcribed", self._on_user_transcript)
        session.on("conversation_item_added", self._on_conversation_item)

    def _on_agent_state(self, event) -> None:
        # "thinking" counts as busy: the framework also commits and skips replies
        # for user turns that land while generation is in flight.
        self._agent_speaking = event.new_state in ("speaking", "thinking")

    def _on_user_transcript(self, event) -> None:
        if not event.is_final or not self._agent_speaking:
            return
        text = event.transcript.strip()
        if not text:
            return
        asyncio.create_task(self._route_user_speech(text))

    async def _route_user_speech(self, text: str) -> None:
        try:
            if is_stop_command(text):
                # Interruption is disabled session-wide, so the handle refuses a
                # soft interrupt; force is the only way a stop keyword cuts in.
                await self._session.interrupt(force=True)
                return
            task_id = self._agent._active_task_id
            if task_id:
                accepted = False
                try:
                    accepted = await self._worker.steer_task(task_id, text)
                except WorkerError:
                    logger.warning("steer rejected chat task=%s", task_id, exc_info=True)
                if accepted:
                    return
            self._queue_aside(text)
        except Exception:
            logger.warning("overlap routing failed", exc_info=True)

    def _queue_aside(self, text: str) -> None:
        # Drop the oldest when full so one stale entry can never block later asides.
        if len(self._pending_asides) >= self.MAX_ASIDES:
            self._pending_asides.pop(0)
        self._pending_asides.append(text)

    def _on_conversation_item(self, event) -> None:
        item = getattr(event, "item", None)
        if getattr(item, "role", "") != "user":
            return
        text = (getattr(item, "text_content", None) or "").strip()
        if text not in self._pending_asides:
            return
        self._pending_asides.remove(text)
        asyncio.create_task(self._flush_asides(item))

    async def _flush_asides(self, item) -> None:
        # The framework commits the aside and skips its reply; answer once the
        # session is idle and the commit is still the last unanswered user message.
        await self._session.wait_for_idle()
        items = self._agent.chat_ctx.items
        if items and items[-1] is item:
            await self._session.generate_reply()


def log_conversation_item(event) -> None:
    item = getattr(event, "item", None)
    role = getattr(item, "role", "")
    text = getattr(item, "text_content", None) or ""
    if text:
        logger.info("conversation_item role=%s text=%s", role, text.replace("\n", " "))


async def publish_voice_events(room, queue: asyncio.Queue[dict]) -> None:
    while True:
        payload = await queue.get()
        try:
            await room.local_participant.publish_data(
                json.dumps(payload, separators=(",", ":")),
                reliable=True,
                topic=VOICE_EVENT_TOPIC,
            )
        except Exception:
            logger.warning("voice event publish failed", exc_info=True)


def register_voice_events(session: AgentSession, room) -> asyncio.Task:
    queue: asyncio.Queue[dict] = asyncio.Queue()

    def emit(payload: dict) -> None:
        queue.put_nowait(payload)

    def on_conversation_item(event) -> None:
        log_conversation_item(event)
        item = getattr(event, "item", None)
        role = getattr(item, "role", "")
        text = (getattr(item, "text_content", None) or "").strip()
        if role == "assistant" and text:
            emit({"type": "assistant_text", "text": text})

    def on_user_transcribed(event) -> None:
        if event.is_final:
            text = event.transcript.strip()
            if text:
                emit({"type": "user_transcript", "text": text})

    def on_user_state(event) -> None:
        if event.new_state == "speaking" and event.old_state != "speaking":
            emit({"type": "user_speaking", "speaking": True})
        elif event.old_state == "speaking" and event.new_state != "speaking":
            emit({"type": "user_speaking", "speaking": False})

    def on_agent_state(event) -> None:
        if event.new_state == "speaking" and event.old_state != "speaking":
            emit({"type": "agent_speaking", "speaking": True})
        elif event.old_state == "speaking" and event.new_state != "speaking":
            emit({"type": "agent_speaking", "speaking": False})

    session.on("conversation_item_added", on_conversation_item)
    session.on("user_input_transcribed", on_user_transcribed)
    session.on("user_state_changed", on_user_state)
    session.on("agent_state_changed", on_agent_state)
    return asyncio.create_task(publish_voice_events(room, queue), name="voice-events-publisher")


def build_session(settings: Settings) -> AgentSession:
    if not settings.llm_api_key:
        raise RuntimeError("OPENROUTER_API_KEY is required for the conversational LLM")

    stt = openai.STT(
        base_url=settings.stt_base_url,
        api_key=settings.stt_api_key,
        model=settings.stt_model,
        language="en",
        use_realtime=False,
    )
    llm = openai.LLM(
        base_url=settings.llm_base_url,
        api_key=settings.llm_api_key,
        model=settings.llm_model,
    )
    tts = openai.TTS(
        base_url=settings.tts_base_url,
        api_key=settings.tts_api_key,
        model=settings.tts_model,
        voice=settings.tts_voice,
        response_format=settings.tts_response_format,
        sample_rate=settings.tts_sample_rate,
    )
    return AgentSession(
        stt=stt,
        llm=llm,
        tts=tts,
        vad=silero.VAD.load(min_silence_duration=0.4),
        tool_handling=ASYNC_TOOL_HANDLING,
        aec_warmup_duration=1.0,
        turn_handling={
            "interruption": {
                "enabled": False,
                # Keep real mic audio flowing to STT while the agent speaks so the
                # overlap router still sees transcripts instead of silence frames.
                "discard_audio_if_uninterruptible": False,
            },
        },
    )


def _voice_turns(agent: VoiceAgent) -> list[tuple[str, str]]:
    """Return the spoken (role, text) turns currently in the agent's chat context."""
    turns: list[tuple[str, str]] = []
    for item in agent.chat_ctx.items:
        role = getattr(item, "role", "")
        if role not in ("user", "assistant"):
            continue
        text = (getattr(item, "text_content", None) or "").strip()
        if text:
            turns.append((role, text))
    return turns


async def entrypoint(ctx: JobContext, settings: Settings | None = None) -> None:
    settings = settings or Settings.from_env()
    chat_id = ctx.room.name
    logger.info("starting LiveKit voice agent chat_id=%s", chat_id)
    await ctx.connect()

    worker = WorkerClient(
        settings.worker_url,
        poll_interval=settings.worker_poll_interval,
    )
    ctx.add_shutdown_callback(worker.close)

    seeded = ChatContext.empty()
    for role, text in voice_memory.load(chat_id):
        seeded.add_message(role=role, content=text)
    agent = VoiceAgent(chat_id, worker, chat_ctx=seeded)
    session = build_session(settings)
    OverlapRouter(session, agent, worker)  # subscribes overlap handlers to the session
    publisher = register_voice_events(session, ctx.room)

    @session.on("close")
    def on_session_close(event) -> None:
        publisher.cancel()
        voice_memory.save(chat_id, _voice_turns(agent))
        reason = getattr(event, "reason", "session closed")
        logger.info("LiveKit voice agent session closed reason=%s chat_id=%s", reason, chat_id)
        ctx.shutdown(reason=f"session closed: {reason}")

    room_options = RoomOptions(close_on_disconnect=True, delete_room_on_close=True)
    await session.start(agent=agent, room=ctx.room, room_options=room_options)
    logger.info("LiveKit voice agent ready chat_id=%s", chat_id)


def main() -> None:
    settings = Settings.from_env()
    if not settings.llm_api_key:
        raise RuntimeError("OPENROUTER_API_KEY is required for the conversational LLM")
    cli.run_app(
        WorkerOptions(
            entrypoint_fnc=entrypoint,
            ws_url=settings.livekit_url,
            api_key=settings.livekit_api_key,
            api_secret=settings.livekit_api_secret,
        )
    )


if __name__ == "__main__":
    main()
