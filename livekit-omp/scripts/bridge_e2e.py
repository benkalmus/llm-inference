#!/usr/bin/env python3
from __future__ import annotations

import argparse
import asyncio
import base64
import json
import shutil
import tempfile
import time
import urllib.request
import uuid
import wave
from pathlib import Path

import aiohttp
from e2e import DEV_KEY, DEV_SECRET, DEV_URL, PROJECT, REPO, FakeSpeechServer, Harness

BRIDGE_TOKEN = "test-bridge-token"
WORKER_URL = "http://127.0.0.1:8770"


async def wait_for_store_turns(room: str, timeout: float = 20.0) -> list[dict]:
    """Poll the worker voice store until it holds the spoken turns for the room,
    proving the store mirrors the live chat. The fake-speech transcripts are
    deterministic, so require the actual user text, not just the roles."""
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            async with aiohttp.ClientSession() as session, session.get(
                f"{WORKER_URL}/v1/voice/turns", params={"chat_id": room, "limit": 50}
            ) as response:
                if response.status == 200:
                    body = await response.json()
                    turns = body.get("turns", [])
                    roles = {t.get("role") for t in turns}
                    user_text = " ".join(t.get("text", "") for t in turns if t.get("role") == "user")
                    lowered = user_text.lower()
                    if (
                        "user" in roles
                        and "assistant" in roles
                        and ("two plus two" in lowered or "2 plus 2" in lowered)
                        and "zebra" in lowered
                    ):
                        return turns
        except Exception:
            pass
        await asyncio.sleep(0.2)
    raise TimeoutError(f"voice store never held the spoken turns for room {room}")


def read_wav_pcm_24k(path: Path) -> bytes:
    import audioop

    with wave.open(str(path), "rb") as wav:
        if wav.getsampwidth() != 2:
            raise ValueError(f"{path}: expected 16-bit PCM")
        channels = wav.getnchannels()
        rate = wav.getframerate()
        data = wav.readframes(wav.getnframes())
    if channels == 2:
        data = audioop.tomono(data, 2, 0.5, 0.5)
    elif channels != 1:
        raise ValueError(f"{path}: unsupported channels {channels}")
    if rate != 24000:
        data, _ = audioop.ratecv(data, 2, 1, rate, 24000, None)
    return data


async def wait_event(events: list[dict], predicate, timeout: float, start: int = 0) -> tuple[dict, int]:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        for index in range(start, len(events)):
            if predicate(events[index]):
                return events[index], index
        await asyncio.sleep(0.05)
    raise TimeoutError(f"event timeout; saw {events[start:]}")


class BridgeClient:
    def __init__(self, ws: aiohttp.ClientWebSocketResponse, events: list[dict], reader: asyncio.Task, session: aiohttp.ClientSession) -> None:
        self.ws = ws
        self.events = events
        self.reader = reader
        self.session = session

    @classmethod
    async def connect(cls, room: str) -> BridgeClient:
        session = aiohttp.ClientSession()
        headers = {"X-OpenWebUI-Chat-Id": room, "Authorization": f"Bearer {BRIDGE_TOKEN}"}
        ws = await session.ws_connect(
            "http://127.0.0.1:8780/v1/realtime?model=omp",
            headers=headers,
            max_msg_size=4 * 1024 * 1024,
        )
        events: list[dict] = []

        async def reader() -> None:
            async for message in ws:
                if message.type == aiohttp.WSMsgType.TEXT:
                    event = json.loads(message.data)
                    # Monotonic arrival time lets latency measurements subtract the
                    # send moment without polling granularity.
                    event["_t"] = time.monotonic()
                    events.append(event)

        task = asyncio.create_task(reader())
        client = cls(ws, events, task, session)
        await wait_event(events, lambda e: e.get("type") == "session.created", 10)
        await ws.send_json({"type": "session.update", "session": {"type": "realtime"}})
        await wait_event(events, lambda e: e.get("type") == "session.updated", 20)
        return client

    async def close(self) -> None:
        await self.ws.close()
        self.reader.cancel()
        await self.session.close()

    async def send_wav(self, path: Path) -> None:
        data = read_wav_pcm_24k(path)
        data += b"\x00" * (24000 * 2 * 700 // 1000)
        chunk_bytes = 24000 * 2 * 20 // 1000
        for offset in range(0, len(data), chunk_bytes):
            chunk = data[offset : offset + chunk_bytes]
            await self.ws.send_json(
                {
                    "type": "input_audio_buffer.append",
                    "audio": base64.b64encode(chunk).decode(),
                }
            )
            await asyncio.sleep(0.02)

    async def wait_user_transcript(self, start: int, timeout: float) -> tuple[dict, int]:
        return await wait_event(
            self.events,
            lambda e: e.get("type") == "conversation.item.input_audio_transcription.completed",
            timeout,
            start,
        )

    async def wait_response(self, start: int, expected: str | tuple[str, ...], timeout: float) -> dict:
        expected_terms = (expected,) if isinstance(expected, str) else expected
        deadline = time.monotonic() + timeout
        states: dict[str, dict] = {}
        scan = start
        while time.monotonic() < deadline:
            while scan < len(self.events):
                event = self.events[scan]
                scan += 1
                kind = event.get("type")
                response_id = event.get("response_id", "")
                if kind == "response.created":
                    response_id = event["response"]["id"]
                    states[response_id] = {"transcript": "", "audio_bytes": 0, "done_status": "", "first_audio_t": None}
                elif kind == "response.output_audio.delta":
                    state = states.setdefault(response_id, {"transcript": "", "audio_bytes": 0, "done_status": "", "first_audio_t": None})
                    state["audio_bytes"] += len(base64.b64decode(event["delta"], validate=True))
                    if state["first_audio_t"] is None:
                        state["first_audio_t"] = event.get("_t")
                elif kind == "response.output_audio_transcript.delta":
                    state = states.setdefault(response_id, {"transcript": "", "audio_bytes": 0, "done_status": "", "first_audio_t": None})
                    state["transcript"] += event.get("delta", "")
                elif kind == "response.output_audio_transcript.done":
                    state = states.setdefault(response_id, {"transcript": "", "audio_bytes": 0, "done_status": "", "first_audio_t": None})
                    state["transcript"] = event.get("transcript", state["transcript"])
                elif kind == "response.done":
                    response_id = event["response"]["id"]
                    state = states.setdefault(response_id, {"transcript": "", "audio_bytes": 0, "done_status": "", "first_audio_t": None})
                    state["done_status"] = event["response"].get("status", "")
            for response_id, state in states.items():
                transcript = state["transcript"].lower()
                if (
                    any(term.lower() in transcript for term in expected_terms)
                    and state["audio_bytes"] > 0
                    and state["done_status"]
                ):
                    return {
                        "response_id": response_id,
                        "transcript": state["transcript"],
                        "audio_bytes": state["audio_bytes"],
                        "done_status": state["done_status"],
                        "_t": state["first_audio_t"],
                    }
            await asyncio.sleep(0.05)
        raise TimeoutError(f"response timeout for {expected!r}: states={states}")

    async def collect_responses(self, start: int, expected: str | tuple[str, ...]) -> list[dict]:
        """Collect all completed responses matching the expected terms from the
        event stream, not just the first. Used to catch duplicate replies when
        STT splits one clip into multiple user items."""
        expected_terms = (expected,) if isinstance(expected, str) else expected
        states: dict[str, dict] = {}
        scan = start
        for event in self.events[scan:]:
            kind = event.get("type")
            response_id = event.get("response_id", "")
            if kind == "response.created":
                response_id = event["response"]["id"]
                states[response_id] = {"transcript": "", "audio_bytes": 0, "done_status": "", "first_audio_t": None}
            elif kind == "response.output_audio.delta":
                state = states.setdefault(response_id, {"transcript": "", "audio_bytes": 0, "done_status": "", "first_audio_t": None})
                state["audio_bytes"] += len(base64.b64decode(event["delta"], validate=True))
                if state["first_audio_t"] is None:
                    state["first_audio_t"] = event.get("_t")
            elif kind == "response.output_audio_transcript.delta":
                state = states.setdefault(response_id, {"transcript": "", "audio_bytes": 0, "done_status": "", "first_audio_t": None})
                state["transcript"] += event.get("delta", "")
            elif kind == "response.output_audio_transcript.done":
                state = states.setdefault(response_id, {"transcript": "", "audio_bytes": 0, "done_status": "", "first_audio_t": None})
                state["transcript"] = event.get("transcript", state["transcript"])
            elif kind == "response.done":
                response_id = event["response"]["id"]
                state = states.setdefault(response_id, {"transcript": "", "audio_bytes": 0, "done_status": "", "first_audio_t": None})
                state["done_status"] = event["response"].get("status", "")
        results = []
        for response_id, state in states.items():
            transcript = state["transcript"].lower()
            if (
                any(term.lower() in transcript for term in expected_terms)
                and state["audio_bytes"] > 0
                and state["done_status"]
            ):
                results.append({
                    "response_id": response_id,
                    "transcript": state["transcript"],
                    "audio_bytes": state["audio_bytes"],
                    "done_status": state["done_status"],
                    "_t": state["first_audio_t"],
                })
        return results


async def run_bridge_scenario(clips_dir: Path, log_dir: Path, fake_speech: bool) -> dict:
    fake_server = None
    extra_env: dict[str, str] = {}
    if fake_speech:
        fake_server = FakeSpeechServer(
            [
                "What is two plus two? Please answer in one short sentence.",
                "Use the omp task tool to run the shell command sleep 12 then printf zebra. Tell me the exact output when it finishes.",
            ]
        )
        await fake_server.start()
        extra_env = {
            "OMP_VOICE_STT_BASE_URL": f"http://127.0.0.1:{fake_server.port}/v1",
            "OMP_VOICE_TTS_BASE_URL": f"http://127.0.0.1:{fake_server.port}/v1",
        }
    harness = Harness(clips_dir, log_dir, extra_env)
    await harness.start()
    bridge_bin = REPO / "speech-omp-proxy/livekit-bridge"
    bridge_log = log_dir / "bridge.log"
    harness._spawn(
        "bridge",
        [
            str(bridge_bin),
            "--listen", "127.0.0.1:8780",
            "--token-listen", "127.0.0.1:8781",
            "--livekit-url", DEV_URL,
            "--livekit-api-key", DEV_KEY,
            "--livekit-api-secret", DEV_SECRET,
            "--bridge-token", BRIDGE_TOKEN,
        ],
        bridge_log,
    )
    client: BridgeClient | None = None
    room = str(uuid.uuid4())
    result: dict = {}
    try:
        deadline = time.monotonic() + 20
        while time.monotonic() < deadline:
            try:
                with urllib.request.urlopen("http://127.0.0.1:8780/health", timeout=1) as response:
                    if response.status == 200:
                        break
            except Exception:
                await asyncio.sleep(0.2)
        else:
            raise TimeoutError("bridge health endpoint did not start")

        token_request = urllib.request.Request(
            f"http://127.0.0.1:8781/livekit/token?room={room}&identity=android",
            headers={"Authorization": f"Bearer {BRIDGE_TOKEN}"},
        )
        with urllib.request.urlopen(token_request, timeout=2) as response:
            token_data = json.loads(response.read().decode())
        if not token_data.get("token") or token_data.get("room") != room or token_data.get("url") != DEV_URL:
            raise AssertionError(f"bad token response: {token_data}")

        client = await BridgeClient.connect(room)
        await client.send_wav(clips_dir / "hello.wav")
        hello_send_done = time.monotonic()
        await wait_event(client.events, lambda e: e.get("type") == "input_audio_buffer.speech_started", 30)
        user_event, _ = await client.wait_user_transcript(0, 30)
        hello_text = user_event["transcript"].lower()
        if "two plus two" not in hello_text and "2 plus 2" not in hello_text:
            raise AssertionError(f"unexpected hello transcript: {user_event}")
        await client.ws.send_json({"type": "response.create", "response": {"metadata": {"input_item_id": user_event["item_id"]}}})
        # The agent phrases the answer as "4" or "four" depending on the model's
        # mood, so accept either spelling. Collect all responses for this turn,
        # not just the first match, to catch duplicate replies from STT splits.
        hello_first = await client.wait_response(0, ("four", " 4"), 30)
        # Wait for quiescence: no new responses for 5 seconds.
        await asyncio.sleep(5)
        hello_all = await client.collect_responses(0, ("four", " 4"))
        result["hello"] = hello_first
        result["hello_response_count"] = len(hello_all)
        result["hello_all_transcripts"] = [r["transcript"] for r in hello_all]
        result["hello_latency_s"] = round(hello_first["_t"] - hello_send_done, 3) if hello_first["_t"] else None
        if len(hello_all) != 1:
            raise AssertionError(f"hello turn produced {len(hello_all)} responses, expected 1: {result['hello_all_transcripts']}")

        task_start = len(client.events)
        await client.send_wav(clips_dir / "task.wav")
        task_send_done = time.monotonic()
        task_user, _ = await client.wait_user_transcript(task_start, 30)
        if "zebra" not in task_user["transcript"].lower():
            raise AssertionError(f"unexpected task transcript: {task_user}")
        await client.ws.send_json({"type": "response.create", "response": {"metadata": {"input_item_id": task_user["item_id"]}}})
        task_result = await client.wait_response(task_start, "zebra", 90)
        result["task"] = task_result
        result["task_latency_s"] = round(task_result["_t"] - task_send_done, 3) if task_result["_t"] else None
        result["token"] = {"url": token_data["url"], "room": token_data["room"], "identity": token_data["identity"]}

        # The store mirrors the chat: every spoken turn travelled
        # Open WebUI -> LiveKit -> store, so it must now hold this room's turns.
        turns = await wait_for_store_turns(room)
        result["store_turns"] = len(turns)
        result["store_roles"] = sorted({t.get("role") for t in turns})
    finally:
        if client is not None:
            await client.close()
        await harness.stop()
        if fake_server is not None:
            await fake_server.stop()
    return result


async def main_async(args: argparse.Namespace) -> None:
    log_dir = Path(tempfile.mkdtemp(prefix="livekit-bridge-e2e-"))
    print(f"bridge e2e logs: {log_dir}")
    clips_dir = args.clips_dir
    if args.fake_speech:
        clips_dir = log_dir / "clips"
        clips_dir.mkdir()
        speech_clip = PROJECT / "testdata/fake_speech.wav"
        if not speech_clip.is_file():
            raise SystemExit(f"missing speech fixture {speech_clip}")
        for name in ("hello.wav", "task.wav"):
            shutil.copyfile(speech_clip, clips_dir / name)
    if clips_dir is None:
        raise SystemExit("--clips-dir is required unless --fake-speech is used")
    result = await run_bridge_scenario(clips_dir, log_dir, args.fake_speech)
    print(json.dumps(result, indent=2))
    if result["hello"]["done_status"] != "completed" or result["task"]["done_status"] != "completed":
        raise SystemExit("bridge response did not complete")


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--clips-dir", type=Path)
    parser.add_argument("--fake-speech", action="store_true")
    args = parser.parse_args()
    asyncio.run(main_async(args))


if __name__ == "__main__":
    main()
