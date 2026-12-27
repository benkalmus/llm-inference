#!/usr/bin/env python3
from __future__ import annotations

import argparse
import asyncio
import contextlib
import io
import json
import math
import os
import random
import re
import shutil
import signal
import socket
import struct
import subprocess
import sys
import tempfile
import time
import urllib.request
import uuid
import wave
from pathlib import Path

from aiohttp import web


def _quiet_noise(seconds: float = 1.0, amplitude: int = 700) -> bytes:
    """Quiet mono 48k noise the VAD activation threshold rejects."""
    rng = random.Random(7)
    frames = int(48000 * seconds)
    return b"".join(
        struct.pack("<h", rng.randint(-amplitude, amplitude)) for _ in range(frames)
    )

PROJECT = Path(__file__).resolve().parents[1]
REPO = PROJECT.parent
SCRIPTS = PROJECT / "scripts"
sys.path.insert(0, str(PROJECT))
sys.path.insert(0, str(SCRIPTS))

from audio_client import AudioClient, write_wav_pcm_48k  # noqa: E402

from livekit_omp.worker_client import WorkerClient  # noqa: E402

DEV_URL = "ws://127.0.0.1:7880"
DEV_KEY = "devkey"
DEV_SECRET = "secret"


def wait_port(port: int, timeout: float = 20.0) -> None:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            with socket.create_connection(("127.0.0.1", port), timeout=0.3):
                return
        except OSError:
            time.sleep(0.2)
    raise TimeoutError(f"port {port} did not open")


def http_json(url: str, payload: dict | None = None, timeout: float = 30.0) -> dict:
    if payload is None:
        request = urllib.request.Request(url)
    else:
        request = urllib.request.Request(
            url,
            data=json.dumps(payload).encode(),
            headers={"Content-Type": "application/json"},
            method="POST",
        )
    with urllib.request.urlopen(request, timeout=timeout) as response:
        body = response.read()
    return json.loads(body) if body else {}


def read_assistant_items(log_path: Path) -> list[str]:
    if not log_path.exists():
        return []
    items: list[str] = []
    with log_path.open("r", errors="replace") as handle:
        for line in handle:
            line = line.strip()
            if not line.startswith("{"):
                continue
            try:
                record = json.loads(line)
            except json.JSONDecodeError:
                continue
            message = record.get("message", "")
            match = re.match(r"conversation_item role=assistant text=(.*)", message)
            if match:
                items.append(match.group(1))
    return items


async def wait_for_assistant_item(
    log_path: Path,
    start_index: int,
    pattern: str,
    timeout: float,
) -> tuple[str, int]:
    deadline = time.monotonic() + timeout
    compiled = re.compile(pattern, re.IGNORECASE)
    while time.monotonic() < deadline:
        items = read_assistant_items(log_path)
        for offset, item in enumerate(items[start_index:]):
            if compiled.search(item):
                return item, start_index + offset
        await asyncio.sleep(0.2)
    raise TimeoutError(
        f"assistant log did not match {pattern!r}; items={read_assistant_items(log_path)[start_index:]}"
    )


async def wait_for_assistant(
    log_path: Path,
    start_index: int,
    pattern: str,
    timeout: float,
) -> str:
    item, _ = await wait_for_assistant_item(log_path, start_index, pattern, timeout)
    return item


async def wait_for_log_line(log_path: Path, needle: str, timeout: float) -> None:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if log_path.exists() and needle in log_path.read_text(errors="replace"):
            return
        await asyncio.sleep(0.2)
    raise TimeoutError(f"log {log_path} did not contain {needle!r}")


def count_log_matches(log_path: Path, needle: str) -> int:
    if not log_path.exists():
        return 0
    return log_path.read_text(errors="replace").count(needle)


async def wait_for_agent_idle(log_path: Path, settle: float = 2.5, timeout: float = 20) -> None:
    """Wait until the agent stops adding assistant items for `settle` seconds.

    A conversational send that lands while the agent is still generating is
    skipped (interruption is disabled), so each turn waits for the previous
    one to finish before sending.
    """
    deadline = time.monotonic() + timeout
    last_count = len(read_assistant_items(log_path))
    last_change = time.monotonic()
    while time.monotonic() < deadline:
        await asyncio.sleep(0.3)
        count = len(read_assistant_items(log_path))
        if count != last_count:
            last_count = count
            last_change = time.monotonic()
        elif time.monotonic() - last_change >= settle:
            return


async def wait_for_log_count(log_path: Path, needle: str, count: int, timeout: float) -> None:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if count_log_matches(log_path, needle) >= count:
            return
        await asyncio.sleep(0.2)
    raise TimeoutError(f"log {log_path} did not reach {count} matches of {needle!r}")


async def wait_for_mapping(session_map: Path, chat_id: str, timeout: float) -> str:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if session_map.exists():
            try:
                mapping = json.loads(session_map.read_text())
            except json.JSONDecodeError:
                mapping = {}
            if chat_id in mapping:
                return mapping[chat_id]
        await asyncio.sleep(0.25)
    raise TimeoutError(f"no OMP session mapping for chat {chat_id}")


class FakeSpeechServer:
    def __init__(self, transcripts: list[str]) -> None:
        self.transcripts = transcripts
        self.index = 0
        self.started = 0
        self.runner: web.AppRunner | None = None
        self.port = 0

    async def start(self) -> None:
        app = web.Application()
        app.router.add_post("/v1/audio/transcriptions", self._transcribe)
        app.router.add_post("/v1/audio/speech", self._speech)
        self.runner = web.AppRunner(app)
        await self.runner.setup()
        site = web.TCPSite(self.runner, "127.0.0.1", 0)
        await site.start()
        self.port = self.runner.addresses[0][1]

    async def stop(self) -> None:
        if self.runner is not None:
            await self.runner.cleanup()

    async def _transcribe(self, request: web.Request) -> web.Response:
        await request.read()
        self.started += 1
        if self.index < len(self.transcripts):
            text = self.transcripts[self.index]
            self.index += 1
        else:
            text = "What is two plus two?"
        return web.json_response({"text": text})

    async def _speech(self, request: web.Request) -> web.Response:
        body = await request.read()
        # Scale utterance length by text so a long story keeps the agent
        # speaking long enough for mid-speech probes to land during speech.
        try:
            text = json.loads(body).get("input", "")
        except (json.JSONDecodeError, UnicodeDecodeError):
            text = ""
        duration = min(6.0, max(0.5, len(text) / 50))
        sample_rate = 24000
        samples = bytearray()
        for i in range(int(sample_rate * duration)):
            sample = int(6000 * math.sin(2 * math.pi * 440 * i / sample_rate))
            samples.extend(struct.pack("<h", sample))
        with io.BytesIO() as buffer:
            with wave.open(buffer, "wb") as wav:
                wav.setnchannels(1)
                wav.setsampwidth(2)
                wav.setframerate(sample_rate)
                wav.writeframes(bytes(samples))
            return web.Response(body=buffer.getvalue(), content_type="audio/wav")


class Harness:
    def __init__(self, clips_dir: Path, log_dir: Path, agent_env_overrides: dict[str, str] | None = None) -> None:
        self.clips_dir = clips_dir
        self.log_dir = log_dir
        self.agent_env_overrides = agent_env_overrides or {}
        self.session_map = log_dir / "sessions.json"
        self.server_log = log_dir / "livekit-server.log"
        self.worker_log = log_dir / "worker.log"
        self.agent_log = log_dir / "agent.log"
        self.processes: list[tuple[str, subprocess.Popen]] = []

    def _spawn(self, name: str, args: list[str], log_path: Path, *, cwd: Path | None = None, env: dict | None = None) -> None:
        log_handle = log_path.open("w")
        proc = subprocess.Popen(
            args,
            cwd=str(cwd) if cwd else None,
            env=env,
            stdout=log_handle,
            stderr=subprocess.STDOUT,
            start_new_session=True,
        )
        self.processes.append((name, proc))

    async def start(self) -> None:
        livekit_bin = shutil.which("livekit-server") or str(Path.home() / ".local/bin/livekit-server")
        worker_bin = REPO / "speech-omp-proxy/voice-omp-worker"
        omp_bin = shutil.which("omp") or "/home/linuxbrew/.linuxbrew/bin/omp"
        wrapper = REPO / "configs/run-speech-omp-proxy.sh"
        env_file = Path.home() / ".config/speech-realtime.env"
        overlay = REPO / "configs/voice-omp-overlay.yml"
        venv_python = PROJECT / ".venv/bin/python"

        self._spawn(
            "livekit-server",
            [livekit_bin, "--dev", "--bind", "127.0.0.1", "--node-ip", "127.0.0.1"],
            self.server_log,
        )
        wait_port(7880)
        worker_env = os.environ.copy()
        worker_env.update(
            {
                "LIVEKIT_URL": DEV_URL,
                "LIVEKIT_API_KEY": DEV_KEY,
                "LIVEKIT_API_SECRET": DEV_SECRET,
            }
        )
        self._spawn(
            "worker",
            [
                str(wrapper),
                str(env_file),
                str(worker_bin),
                "--listen",
                "127.0.0.1:8770",
                "--omp-bin",
                omp_bin,
                "--omp-config",
                str(overlay),
                "--session-map",
                str(self.session_map),
            ],
            self.worker_log,
            env=worker_env,
        )
        deadline = time.monotonic() + 20
        while time.monotonic() < deadline:
            try:
                http_json("http://127.0.0.1:8770/health", timeout=1)
                break
            except Exception:
                await asyncio.sleep(0.2)
        else:
            raise TimeoutError("worker health endpoint did not start")

        agent_env = os.environ.copy()
        agent_env.update(
            {
                "LIVEKIT_URL": DEV_URL,
                "LIVEKIT_API_KEY": DEV_KEY,
                "LIVEKIT_API_SECRET": DEV_SECRET,
                "OMP_WORKER_URL": "http://127.0.0.1:8770",
            }
        )
        agent_env.update(self.agent_env_overrides)
        self._spawn(
            "agent",
            [
                str(wrapper),
                str(env_file),
                str(venv_python),
                "-m",
                "livekit_omp.agent",
                "start",
            ],
            self.agent_log,
            cwd=PROJECT,
            env=agent_env,
        )
        await wait_for_log_line(self.agent_log, "registered worker", 30)

    async def stop(self) -> None:
        for _, proc in reversed(self.processes):
            try:
                os.killpg(os.getpgid(proc.pid), signal.SIGTERM)
            except ProcessLookupError:
                continue
        deadline = time.monotonic() + 5
        for _, proc in reversed(self.processes):
            remaining = max(0.0, deadline - time.monotonic())
            try:
                proc.wait(timeout=remaining)
            except subprocess.TimeoutExpired:
                with contextlib.suppress(ProcessLookupError):
                    os.killpg(os.getpgid(proc.pid), signal.SIGKILL)


def turn_latency(client, send_done: float) -> float | None:
    """Seconds from send completion to the first agent audio, or None when the
    first sound predates the send (residual from the previous turn)."""
    if client.first_sound_at is None or client.first_sound_at <= send_done:
        return None
    return round(client.first_sound_at - send_done, 3)


async def run_scenario(
    clips_dir: Path,
    log_dir: Path,
    timeout: float,
    fake_speech: bool = False,
) -> dict:
    fake_server: FakeSpeechServer | None = None
    extra_env: dict[str, str] = {}
    if fake_speech:
        fake_server = FakeSpeechServer(
            [
                "What is two plus two? Please answer in one short sentence.",
                "Use the omp task tool to run the shell command sleep 12 then printf zebra. Tell me the exact output when it finishes.",
                "While that runs, what color is the sky? Answer in one short sentence.",
                "Tell me a long detailed story about a cat, at least five sentences, describing its day.",
                "Uh-huh.",
                "Actually, what is the capital of France? Answer in one short sentence.",
                "Call the omp task tool and ask the OMP session to repeat the exact token it printed in the previous task.",
            ]
        )
        await fake_server.start()
        extra_env = {
            "OMP_VOICE_STT_BASE_URL": f"http://127.0.0.1:{fake_server.port}/v1",
            "OMP_VOICE_TTS_BASE_URL": f"http://127.0.0.1:{fake_server.port}/v1",
        }
    harness = Harness(clips_dir, log_dir, extra_env)
    await harness.start()
    result: dict = {}
    room = str(uuid.uuid4())
    client: AudioClient | None = None
    try:
        client = AudioClient(DEV_URL, DEV_KEY, DEV_SECRET, room, identity="e2e-user-1")
        await client.connect()
        await wait_for_log_line(harness.agent_log, f"LiveKit voice agent ready chat_id={room}", 15)
        await wait_for_log_line(harness.agent_log, "RoomIO linked to participant", 15)

        assistant_start = len(read_assistant_items(harness.agent_log))
        await client.clear_capture()
        await client.send_wav(clips_dir / "hello.wav")
        send_done = time.monotonic()
        hello_audio = await client.wait_for_audio(timeout=30)
        result["hello_latency_s"] = turn_latency(client, send_done)
        result["hello_answer"] = await wait_for_assistant(
            harness.agent_log, assistant_start, r"\b(4|four)\b", 30
        )
        write_wav_pcm_48k(log_dir / "hello-response.wav", hello_audio)

        task_start = len(read_assistant_items(harness.agent_log))
        await client.clear_capture()
        await client.send_wav(clips_dir / "task.wav")
        task_send_done = time.monotonic()
        ack_audio = await client.wait_for_audio(timeout=20)
        result["task_ack_latency_s"] = turn_latency(client, task_send_done)
        write_wav_pcm_48k(log_dir / "task-ack.wav", ack_audio)
        result["mapping"] = await wait_for_mapping(harness.session_map, room, 25)

        # Let the task announcement finish speaking before the next turn; a send
        # that lands mid-speech is skipped because interruption is disabled.
        await client.clear_capture()
        await client.wait_for_audio(timeout=20)
        await wait_for_agent_idle(harness.agent_log)
        unrelated_start = len(read_assistant_items(harness.agent_log))
        await client.clear_capture()
        await client.send_wav(clips_dir / "unrelated.wav")
        unrelated_send_done = time.monotonic()
        unrelated_audio = await client.wait_for_audio(timeout=25)
        result["unrelated_latency_s"] = turn_latency(client, unrelated_send_done)
        unrelated_answer, unrelated_index = await wait_for_assistant_item(
            harness.agent_log, unrelated_start, r"\bblue\b", 25
        )
        result["unrelated_answer"] = unrelated_answer
        task_answer, task_index = await wait_for_assistant_item(
            harness.agent_log, task_start, r"\bzebra\b", timeout
        )
        result["task_answer"] = task_answer
        result["task_answer_merged_with_unrelated"] = task_index == unrelated_index
        follow_up_audio = await client.wait_for_audio(timeout=15)
        write_wav_pcm_48k(log_dir / "unrelated-and-result.wav", unrelated_audio + follow_up_audio)

        # Barge-in: make the agent speak a story, send quiet noise and a
        # backchannel mid-speech (neither may interrupt), then cut it off with
        # a topic change and confirm the new topic is answered. The story is
        # scaled to ~6s of audio, so a 2.5s wait lands both probes mid-speech.
        # After the sequence exactly two new items may exist: the story and the
        # France answer. A noise or backchannel reply would make it three.
        await wait_for_agent_idle(harness.agent_log)
        story_start = len(read_assistant_items(harness.agent_log))
        await client.clear_capture()
        await client.send_wav(clips_dir / "story.wav")
        await asyncio.sleep(2.5)  # agent starts speaking the scaled story
        await client.send_wav(clips_dir / "noise.wav")  # quiet noise must not interrupt
        await asyncio.sleep(1)
        await client.send_wav(clips_dir / "backchannel.wav")  # "uh-huh" must not interrupt
        await asyncio.sleep(1)
        await client.send_wav(clips_dir / "barge.wav")
        barge_audio = await client.wait_for_audio(timeout=25)
        barge_answer, _ = await wait_for_assistant_item(
            harness.agent_log, story_start, r"\bfrance\b", 25
        )
        result["barge_in_answer"] = barge_answer
        await asyncio.sleep(1.5)  # let the story item commit settle
        story_items = read_assistant_items(harness.agent_log)[story_start:]
        # The story item may be truncated by the interrupt before any keyword
        # lands, so "started" means a non-empty item that is not the France
        # answer exists alongside it.
        result["barge_in_story_started"] = any(
            t.strip() and "france" not in t.lower() for t in story_items
        )
        result["noise_no_interrupt"] = len(story_items) == 2
        result["backchannel_no_interrupt"] = len(story_items) == 2
        write_wav_pcm_48k(log_dir / "barge-in-response.wav", barge_audio)

        job_end_count = count_log_matches(harness.server_log, "job ended")
        await client.close()
        client = None
        await wait_for_log_count(harness.server_log, "job ended", job_end_count + 1, 20)
        await asyncio.sleep(1)

        client = AudioClient(DEV_URL, DEV_KEY, DEV_SECRET, room, identity="e2e-user-2")
        # The worker needs a moment to re-register as available after the first
        # job ends; a job request that lands in that window gets "no servers
        # available", so retry the connect instead of failing the scenario.
        for attempt in range(5):
            try:
                await client.connect()
                break
            except TimeoutError:
                if attempt == 4:
                    raise
                await client.close()
                client = AudioClient(DEV_URL, DEV_KEY, DEV_SECRET, room, identity="e2e-user-2")
                await asyncio.sleep(2)
        await wait_for_log_line(harness.agent_log, f"LiveKit voice agent ready chat_id={room}", 15)
        resume_start = len(read_assistant_items(harness.agent_log))
        await client.clear_capture()
        await client.send_wav(clips_dir / "resume.wav")
        resume_send_done = time.monotonic()
        resume_audio = await client.wait_for_audio(timeout=timeout)
        result["resume_latency_s"] = turn_latency(client, resume_send_done)
        result["resume_answer"] = await wait_for_assistant(
            harness.agent_log, resume_start, r"\bzebra\b", timeout
        )
        write_wav_pcm_48k(log_dir / "resume-response.wav", resume_audio)
        result["resume_mapping"] = json.loads(harness.session_map.read_text()).get(room)

        worker = WorkerClient("http://127.0.0.1:8770", poll_interval=0.25)
        try:
            cancel_prompt = (
                "Use the shell tool to run sleep 25 and then printf late-token. "
                "Do not print the token until the sleep finishes."
            )
            cancel_task_id = await worker.create_task(room, cancel_prompt)
            deadline = time.monotonic() + 45
            while time.monotonic() < deadline:
                task = await worker.get_task(cancel_task_id)
                if task.get("state") == "running":
                    break
                await asyncio.sleep(0.25)
            else:
                raise TimeoutError("cancel task did not reach running state")
            steer_accepted = await worker.steer_task(cancel_task_id, "stop after printing done")
            cancelled = await worker.cancel_task(cancel_task_id)
            result["steer_accepted"] = steer_accepted
            result["cancel_state"] = cancelled.get("state")

            # Session control against the deployed worker binary: new mints a
            # UUID, switch rebinds the chat, swap exchanges two mapped chats.
            other_chat = f"{room}-other"
            fresh = await worker.new_session(room)
            if not fresh:
                raise AssertionError("new_session returned no session id")
            if not await worker.switch_session(room, fresh):
                raise AssertionError("switch_session refused the fresh id")
            await worker.new_session(other_chat)
            if not await worker.swap_session(room, other_chat):
                raise AssertionError("swap_session refused two mapped chats")
            mapping = await worker.sessions()
            if mapping.get(other_chat) != fresh or mapping.get(room) == fresh:
                raise AssertionError(f"swap did not exchange mappings: {mapping}")
            result["session_control"] = {"fresh": fresh, "swapped": True}
        finally:
            await worker.close()
    finally:
        if client is not None:
            await client.close()
        await harness.stop()
        if fake_server is not None:
            await fake_server.stop()
    return result


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--clips-dir", type=Path)
    parser.add_argument("--timeout", type=float, default=90)
    parser.add_argument("--fake-speech", action="store_true")
    args = parser.parse_args()
    log_dir = Path(tempfile.mkdtemp(prefix="livekit-omp-e2e-"))
    print(f"e2e logs: {log_dir}")
    clips_dir = args.clips_dir
    if args.fake_speech:
        clips_dir = log_dir / "clips"
        clips_dir.mkdir()
        speech_clip = PROJECT / "testdata/fake_speech.wav"
        if not speech_clip.is_file():
            raise SystemExit(f"missing speech fixture {speech_clip}")
        for name in ("hello.wav", "task.wav", "unrelated.wav", "resume.wav"):
            shutil.copyfile(speech_clip, clips_dir / name)
        shutil.copyfile(speech_clip, clips_dir / "story.wav")
        shutil.copyfile(speech_clip, clips_dir / "barge.wav")
        shutil.copyfile(speech_clip, clips_dir / "backchannel.wav")
        write_wav_pcm_48k(clips_dir / "noise.wav", _quiet_noise())
    if clips_dir is None:
        raise SystemExit("--clips-dir is required unless --fake-speech is used")
    required = ["hello.wav", "task.wav", "unrelated.wav", "resume.wav", "story.wav", "barge.wav", "backchannel.wav", "noise.wav"]
    missing = [name for name in required if not (clips_dir / name).is_file()]
    if missing:
        raise SystemExit(f"missing clips in {clips_dir}: {', '.join(missing)}")

    result = asyncio.run(run_scenario(clips_dir, log_dir, args.timeout, args.fake_speech))
    print(json.dumps(result, indent=2))
    failures = []
    if result.get("hello_latency_s") is None or result["hello_latency_s"] > 2.0:
        failures.append(f"hello latency {result.get('hello_latency_s')}s exceeds 2s target")
    if result.get("unrelated_latency_s") is None or result["unrelated_latency_s"] > 2.0:
        failures.append(f"unrelated latency {result.get('unrelated_latency_s')}s exceeds 2s target")
    if result.get("resume_mapping") != result.get("mapping"):
        failures.append(
            f"resume mapping mismatch: {result.get('resume_mapping')} != {result.get('mapping')}"
        )
    if not result.get("steer_accepted"):
        failures.append("running task did not accept steering")
    if "france" not in (result.get("barge_in_answer") or "").lower():
        failures.append(f"barge-in topic not answered: {result.get('barge_in_answer')!r}")
    if not result.get("barge_in_story_started"):
        failures.append("barge-in scenario never started the story it cut off")
    if not result.get("noise_no_interrupt"):
        failures.append("quiet noise interrupted the agent")
    if not result.get("backchannel_no_interrupt"):
        failures.append("backchannel interrupted the agent or forced a reply")
    if result.get("cancel_state") != "cancelled":
        failures.append(f"cancel state = {result.get('cancel_state')!r}, want cancelled")
    if failures:
        raise SystemExit("e2e failures: " + "; ".join(failures))


if __name__ == "__main__":
    main()
