from __future__ import annotations

import asyncio
import json
import logging
import re
import urllib.request
from pathlib import Path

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

from .config import Settings
from .echo_guard import EchoGuard
from .tts_context import QWEN_VOICES, ContextTTS
from .worker_client import WorkerClient, WorkerError

logger = logging.getLogger("livekit-omp")
VOICE_EVENT_TOPIC = "omp.voice"
TASK_EVENT_TOPIC = "omp.task"

VOICE_INSTRUCTIONS = """You are a fast, natural voice assistant with a background OMP worker on the user's machine.
Answer ordinary conversation and quick questions yourself immediately.
Use omp_task whenever the user asks you to inspect or change files, run commands, debug code, or perform work on their machine.
Before starting an omp_task, acknowledge in one short sentence such as "On it." Do not restate the task or predict its output. Do not pretend the work is finished while the task is running.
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


def _is_turn_start(item) -> bool:
    """Whether an item begins a conversational turn rather than a tool artifact.

    ChatMessage carries a role; FunctionCall and FunctionCallOutput do not, so a
    missing role means the item is a tool artifact that must not open the window.
    """
    return getattr(item, "role", None) in ("user", "assistant")


def trim_chat_ctx(chat_ctx, max_items: int) -> int:
    """Drop the oldest conversation items so the prompt stays under max_items.

    Leading system items are preserved. The voice store remains the durable
    record, so trimming only bounds the LLM prompt, never the history. The cut
    never lands between a function call and its output, so no orphan tool item
    reaches the next LLM turn. Returns the number of items dropped.
    """
    items = chat_ctx.items
    if len(items) <= max_items:
        return 0
    start = 0
    while start < len(items) and getattr(items[start], "role", "") == "system":
        start += 1
    conversation = items[start:]
    if len(conversation) <= max_items:
        return 0
    drop = len(conversation) - max_items
    while drop < len(conversation) and not _is_turn_start(conversation[drop]):
        drop += 1
    if drop >= len(conversation):
        return 0
    chat_ctx.items = items[:start] + conversation[drop:]
    return drop


# Default async tool handling: the framework's maybe-covered template lets the
# model reply empty when the tool result was already spoken (the "On it." ack),
# so an immediate tool return does not trigger a duplicate spoken turn.
ASYNC_TOOL_HANDLING = {
    "async_options": {},
}


class VoiceAgent(Agent):
    def __init__(
        self,
        chat_id: str,
        worker: WorkerClient,
        chat_ctx: ChatContext | None = None,
        tts: ContextTTS | None = None,
        voice_state_path: str = "",
    ) -> None:
        super().__init__(instructions=VOICE_INSTRUCTIONS, chat_ctx=chat_ctx)
        self.chat_id = chat_id
        self.worker = worker
        self._tts = tts
        self.voice_state_path = voice_state_path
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
        # Return at once so the acknowledgment is spoken before OMP finishes
        # launching; the result is announced by the task event when it lands.
        return "The task is running."

    @function_tool()
    async def cancel_omp_task(self, ctx: RunContext) -> str:
        """Cancel the currently running background OMP task for this conversation."""
        task_id = self._active_task_id
        if not task_id:
            return "There is no running background task."
        await self.worker.cancel_task(task_id)
        self._active_task_id = None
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

    @function_tool()
    async def omp_status(self, ctx: RunContext) -> str:
        """Check the state and latest result of the background OMP task for this conversation.

        Returns a short spoken status: whether a task is running, and if it has
        finished, what it produced or why it failed.
        """
        task_id = self._active_task_id
        try:
            if task_id:
                task = await self.worker.get_task(task_id)
            else:
                # After a reconnect the active id is lost; the worker still
                # holds the task, so fall back to the chat's latest task.
                task = await self.worker.latest_task(self.chat_id)
        except WorkerError:
            return "I could not reach the background task just now."
        if not task:
            return "There is no background task running right now."
        state = task.get("state", "unknown")
        if state == "completed":
            result = (task.get("result") or "").strip()
            return f"The background task finished. {result}"
        if state == "failed":
            return f"The background task failed. {(task.get('error') or '').strip()}"
        if state == "cancelled":
            return "The background task was cancelled."
        return "The background task is still running."

    @function_tool()
    async def omp_sessions(self, ctx: RunContext) -> str:
        """List the OMP sessions this voice worker knows about, one per chat.

        Returns a short spoken list of chat ids and their mapped session ids.
        """
        try:
            mapping = await self.worker.sessions()
        except WorkerError:
            return "I could not reach the session list just now."
        if not mapping:
            return "There are no saved OMP sessions yet."
        entries = [f"{chat} maps to {session}" for chat, session in mapping.items()]
        return f"I know {len(entries)} sessions. " + "; ".join(entries)

    @function_tool()
    async def omp_new_session(self, ctx: RunContext) -> str:
        """Start a fresh OMP session for this conversation, dropping the current one.

        The next message continues in a brand-new OMP session; the spoken history
        stays searchable through omp_transcript and omp_search.
        """
        try:
            session_id = await self.worker.new_session(self.chat_id)
        except WorkerError:
            return "I could not start a new session just now."
        return f"Started a new session, {session_id}. Your next message begins fresh."

    @function_tool()
    async def omp_switch_session(self, ctx: RunContext, session_id: str) -> str:
        """Switch this conversation to another saved OMP session.

        Args:
            session_id: The OMP session id to resume, as listed by omp_sessions.
        """
        target = session_id.strip()
        if not target:
            return "Tell me which session id to switch to."
        try:
            ok = await self.worker.switch_session(self.chat_id, target)
        except WorkerError:
            return "I could not switch sessions just now."
        if not ok:
            return f"I could not switch to session {target}."
        return f"Switched this conversation to session {target}."

    @function_tool()
    async def omp_swap_session(self, ctx: RunContext, other_chat_id: str) -> str:
        """Swap this conversation's OMP session with another chat's, for multitasking.

        Args:
            other_chat_id: The other conversation to exchange sessions with.
        """
        other = other_chat_id.strip()
        if not other:
            return "Tell me which conversation to swap with."
        try:
            ok = await self.worker.swap_session(self.chat_id, other)
        except WorkerError:
            return "I could not swap sessions just now."
        if not ok:
            return f"I could not swap with {other}; both conversations must be saved."
        return f"Swapped sessions with {other}. Each conversation now resumes the other's work."

    @function_tool()
    async def omp_set_voice(self, ctx: RunContext, voice: str) -> str:
        """Change the spoken voice used for this agent, on the fly.

        Args:
            voice: One of the available voices: aiden, dylan, eric, ono_anna,
                ryan, serena, sohee, uncle_fu, vivian.
        """
        choice = voice.strip().lower()
        if not choice:
            return "Tell me which voice to use. Available: " + ", ".join(QWEN_VOICES) + "."
        if choice not in QWEN_VOICES:
            return f"I do not know the voice {choice}. Available: " + ", ".join(QWEN_VOICES) + "."
        if self._tts is None:
            return "Voice switching is not available right now."
        self._tts.update_options(voice=choice)
        if self.voice_state_path:
            try:
                path = Path(self.voice_state_path)
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text(choice, encoding="utf-8")
            except OSError:
                logger.warning("voice state persist failed path=%s", self.voice_state_path)
        return f"Voice set to {choice}. Your next reply will use it."

    @function_tool()
    async def omp_search(self, ctx: RunContext, query: str, limit: int = 5) -> str:
        """Search past spoken turns across conversations for a query.

        Args:
            query: The words to look for in past transcripts.
            limit: How many matches to return (default 5).
        """
        try:
            turns = await self.worker.search_voice(query, limit=limit)
        except WorkerError:
            return "I could not search the conversation history just now."
        if not turns:
            return f"I could not find anything matching {query!r}."
        lines = [f"{t.get('role', '?')}: {t.get('text', '')}" for t in turns if t.get("text")]
        return f"Matches for {query!r}: " + "; ".join(lines)

    @function_tool()
    async def omp_transcript(self, ctx: RunContext, chat_id: str = "", limit: int = 20) -> str:
        """Read the transcript of a conversation from the voice store.

        Args:
            chat_id: The conversation to read; defaults to the current one.
            limit: How many recent turns to read (default 20).
        """
        target = chat_id or self.chat_id
        try:
            turns = await self.worker.voice_turns(target, limit)
        except WorkerError:
            return "I could not reach the transcript just now."
        if not turns:
            return "There is no transcript for that conversation."
        lines = [f"{t.get('role', '?')}: {t.get('text', '')}" for t in turns if t.get("text")]
        return f"Transcript for {target}: " + "; ".join(lines)


class OverlapRouter:
    """Routes user speech that overlaps agent speech instead of letting it interrupt."""

    MAX_ASIDES = 3
    # Short utterances ("yes", "no", "okay", "uh-huh") are backchannels: they
    # steer a live task but never stop the agent or force a reply of their own.
    BACKCHANNEL_MAX_WORDS = 2
    # Utterances this short steer a live task; longer ones are topic changes
    # that queue an aside and are answered once the session goes idle.
    STEER_MAX_WORDS = 5

    def __init__(
        self, session: AgentSession, agent: VoiceAgent, worker: WorkerClient, guard: EchoGuard
    ) -> None:
        self._session = session
        self._agent = agent
        self._worker = worker
        self._guard = guard
        self._agent_speaking = False
        self._pending_asides: list[str] = []
        session.on("agent_state_changed", self._on_agent_state)
        session.on("user_input_transcribed", self._on_user_transcript)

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
        kind, remainder = self._guard.classify(text)
        if kind == "echo":
            return
        if kind == "mixed":
            text = remainder
        asyncio.create_task(self._route_user_speech(text))

    async def _route_user_speech(self, text: str) -> None:
        try:
            if is_stop_command(text):
                logger.info("router: stop command, force interrupt")
                # Interruption is disabled session-wide, so the handle refuses a
                # soft interrupt; force is the only way a stop keyword cuts in.
                await self._session.interrupt(force=True)
                return
            task_id = self._agent._active_task_id
            if task_id and len(text.split()) <= self.STEER_MAX_WORDS:
                accepted = False
                try:
                    accepted = await self._worker.steer_task(task_id, text)
                except WorkerError:
                    logger.warning("steer rejected chat task=%s", task_id, exc_info=True)
                if accepted:
                    logger.info("router: steered to task %s", task_id)
                    return
                logger.info("router: steer rejected, falling through")
            if self.is_backchannel(text):
                logger.info("router: backchannel, no interrupt")
                # Backchannel: steer only, never queue an aside that would force
                # a reply once the agent goes idle.
                return
            # A real interjection does NOT cut the agent off: force-interrupting
            # here cancels the in-flight generation and commits its partial text,
            # truncating the sentence. Queue the aside instead and answer it once
            # the session goes idle, so the agent finishes its current sentence.
            # Flush directly from the router: the framework commits the user item
            # before this async task queues the aside, so the conversation-item
            # event races and would never match.
            logger.info("router: interjection, queue aside")
            self._queue_aside(text)
            asyncio.create_task(self._flush_asides(text))
        except Exception:
            logger.warning("overlap routing failed", exc_info=True)

    def is_backchannel(self, text: str) -> bool:
        return self._agent_speaking and len(text.split()) <= self.BACKCHANNEL_MAX_WORDS

    def _queue_aside(self, text: str) -> None:
        # Drop the oldest when full so one stale entry can never block later asides.
        if len(self._pending_asides) >= self.MAX_ASIDES:
            self._pending_asides.pop(0)
        self._pending_asides.append(text)

    async def _flush_asides(self, text: str) -> None:
        # The framework commits the aside and skips its reply; answer once the
        # session is idle. Coalesce all pending asides into one reply so STT
        # splits of the same clip do not produce duplicate answers.
        await self._session.wait_for_idle()
        if not self._pending_asides:
            return
        # Take all pending asides and clear the queue.
        self._pending_asides.clear()
        # Find the most recent user item and generate one reply for the combined message.
        for candidate in reversed(self._agent.chat_ctx.items):
            if getattr(candidate, "role", "") == "user":
                await self._session.generate_reply()
                break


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


def register_voice_events(session: AgentSession, room, guard: EchoGuard, router: OverlapRouter) -> asyncio.Task:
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
                kind, remainder = guard.classify(text)
                if kind == "echo":
                    return
                if kind == "mixed":
                    text = remainder
                if router.is_backchannel(text):
                    return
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


def build_session(settings: Settings) -> tuple[AgentSession, ContextTTS]:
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
    # ContextTTS picks a Qwen3-TTS delivery instruction per utterance so prosody
    # is intentional and context-driven instead of drifting at random.
    tts = ContextTTS(
        base_url=settings.tts_base_url,
        api_key=settings.tts_api_key,
        model=settings.tts_model,
        voice=settings.tts_voice,
        response_format=settings.tts_response_format,
        sample_rate=settings.tts_sample_rate,
    )
    session = AgentSession(
        stt=stt,
        llm=llm,
        tts=tts,
        # Brave noise threshold: 0.80 activation keeps background noise and
        # single-word blips from registering as speech. Hysteresis is explicit
        # (0.65 deactivation) so a voice that starts above 0.80 does not drop
        # out on the first quiet frame. min_speech_duration stays at the 0.05
        # default so short backchannels ("yes", "uh-huh") still register.
        vad=silero.VAD.load(
            min_silence_duration=0.4,
            activation_threshold=0.80,
            deactivation_threshold=0.65,
        ),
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
    return session, tts


async def announce_dialog(session: AgentSession, prompt: str) -> None:
    """Speak an OMP dialog that needs a decision so the user can answer."""
    text = prompt.strip() or "OMP needs a decision."
    try:
        await session.say(f"OMP needs a decision. {text}")
    except RuntimeError:
        logger.warning("dialog announcement skipped")


async def announce_task_event(session: AgentSession, event: dict) -> None:
    """Speak a short announcement when an OMP task reaches a notable state."""
    task = event.get("task") or {}
    state = task.get("state", "")
    try:
        if state == "completed":
            result = (task.get("result") or "").strip()
            await session.say(
                f"The background task finished. {result}"
            )
        elif state == "failed":
            error = (task.get("error") or "").strip()
            await session.say(
                f"The background task failed. {error}"
            )
    except RuntimeError:
        # Session not running yet, or AMD holding speech; drop the announcement.
        logger.warning("task event announcement skipped state=%s", state)


async def warm_models(settings: Settings) -> None:
    """Load the TTS model before the first spoken turn.

    llama-swap evicts idle models after the global TTL, so a cold call pays a
    multi-second model load on the first utterance. Warming at startup keeps the
    first turn fast; the TTL then holds the models for the life of the call.
    """
    tts_payload = json.dumps(
        {
            "model": settings.tts_model,
            "voice": settings.tts_voice,
            "input": "warming",
            "response_format": "wav",
        }
    ).encode()
    tts_request = urllib.request.Request(
        f"{settings.tts_base_url}/audio/speech",
        data=tts_payload,
        headers={"Content-Type": "application/json"},
        method="POST",
    )

    async def warm(name: str, request: urllib.request.Request) -> None:
        def send() -> None:
            try:
                with urllib.request.urlopen(request, timeout=60) as response:
                    response.read()
            except Exception as exc:
                logger.warning("warm %s failed: %s", name, exc)

        await asyncio.to_thread(send)
        logger.info("warmed %s model", name)

    await warm("tts", tts_request)


async def entrypoint(ctx: JobContext, settings: Settings | None = None) -> None:
    settings = settings or Settings.from_env()
    chat_id = ctx.room.name
    logger.info("starting LiveKit voice agent chat_id=%s", chat_id)
    # Warm before joining so the first utterance never races a cold TTS load;
    # the client waits for the agent to appear.
    await warm_models(settings)
    await ctx.connect()

    worker = WorkerClient(
        settings.worker_url,
        poll_interval=settings.worker_poll_interval,
    )
    pending_dialog: dict[str, str | None] = {"id": None}
    pending_appends: set[asyncio.Task] = set()

    def track_append(role: str, text: str) -> None:
        task = asyncio.create_task(worker.append_voice_turn(chat_id, role, text))
        pending_appends.add(task)
        task.add_done_callback(pending_appends.discard)

    async def flush_appends() -> None:
        if pending_appends:
            await asyncio.gather(*pending_appends, return_exceptions=True)

    # Flush spoken turns before the aiohttp session closes, so the final
    # assistant turn is never lost.
    ctx.add_shutdown_callback(flush_appends)
    ctx.add_shutdown_callback(worker.close)

    # Clear the voice store for this chat so a new OpenWebUI chat does not
    # inherit turns from an older chat that shared the same room name.
    try:
        await worker.clear_voice_turns(chat_id)
    except WorkerError:
        logger.warning("voice clear failed chat_id=%s", chat_id, exc_info=True)
    seeded = ChatContext.empty()
    try:
        for turn in await worker.voice_turns(chat_id):
            role = turn.get("role", "")
            text = turn.get("text", "")
            if role in ("user", "assistant") and text:
                seeded.add_message(role=role, content=text)
    except WorkerError:
        logger.warning("voice seed failed chat_id=%s", chat_id, exc_info=True)
    agent = VoiceAgent(
        chat_id,
        worker,
        chat_ctx=seeded,
        voice_state_path=settings.voice_state_path,
    )
    session, tts = build_session(settings)
    agent._tts = tts
    guard = EchoGuard(is_stop_command)
    router = OverlapRouter(session, agent, worker, guard)  # subscribes overlap handlers to the session
    publisher = register_voice_events(session, ctx.room, guard, router)

    @ctx.room.on("data_received")
    def on_task_event(packet) -> None:
        # The worker pushes OMP task lifecycle events here so the agent learns
        # about finished tasks and turns needing a decision without polling.
        if getattr(packet, "topic", "") != TASK_EVENT_TOPIC:
            return
        try:
            event = json.loads(packet.data)
        except json.JSONDecodeError:
            logger.warning("data_received bad json topic=%s", getattr(packet, "topic", ""), exc_info=True)
            return
        except Exception:
            logger.warning("data_received failed topic=%s", getattr(packet, "topic", ""), exc_info=True)
            return
        logger.info("data_received topic=%s type=%s", getattr(packet, "topic", ""), event.get("type"))
        if event.get("type") != "task_event":
            return
        if event.get("kind") == "needs_input":
            dialog = event.get("dialog") or {}
            pending_dialog["id"] = dialog.get("id")
            asyncio.create_task(announce_dialog(session, dialog.get("prompt") or ""))
        else:
            task = event.get("task") or {}
            if task.get("state") in ("completed", "failed", "cancelled") and task.get("task_id") == agent._active_task_id:
                agent._active_task_id = None
            asyncio.create_task(announce_task_event(session, event))

    @session.on("conversation_item_added")
    def on_item(event) -> None:
        # Persist every committed spoken turn as it happens, so a dropped call
        # never loses what was already said. The assistant's latest text is the
        # echo reference; user text that echoes it is dropped, and a mixed turn
        # is stored as just the user remainder.
        trim_chat_ctx(agent.chat_ctx, settings.max_chat_items)
        item = getattr(event, "item", None)
        role = getattr(item, "role", "")
        text = (getattr(item, "text_content", None) or "").strip()
        if not text:
            return
        if role == "assistant":
            guard.set_reference(text)
            track_append(role, text)
            return
        if role == "user":
            kind, remainder = guard.classify(text)
            if kind == "echo":
                return
            if kind == "mixed":
                text = remainder
            # A pending dialog answer wins over the backchannel filter: a short
            # "yes" during the announcement must still reach the worker.
            if pending_dialog["id"]:
                request_id = pending_dialog["id"]
                pending_dialog["id"] = None
                track_append(role, text)
                asyncio.create_task(worker.answer_dialog(request_id, text))
                return
            if router.is_backchannel(text):
                return
            track_append(role, text)

    @session.on("close")
    def on_session_close(event) -> None:
        publisher.cancel()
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
            # Inference is remote HTTP (llama-swap), so the worker's local CPU
            # load does not reflect its actual capacity. Raise the threshold so
            # the worker does not flap available/unavailable on a busy desktop.
            load_threshold=0.95,
        )
    )


if __name__ == "__main__":
    main()
