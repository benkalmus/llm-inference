#!/usr/bin/env python3
"""End-to-end latency harness for the voice agent.

Measures the time from the end of a spoken utterance to the first agent audio
frame, repeated across iterations so the effect of a growing chat context is
visible. The first few iterations are warmup and excluded from the summary.

Latency is the post-warmup pipeline cost the tuning goal targets: STT finalize
plus conversational LLM first token plus TTS start. Run with --fake-speech for
the deterministic agent-internal number, or against the real STT/TTS servers for
the full pipeline.
"""

from __future__ import annotations

import argparse
import asyncio
import json
import statistics
import sys
import tempfile
import time
import uuid
from pathlib import Path

PROJECT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(PROJECT))
sys.path.insert(0, str(PROJECT / "scripts"))

from audio_client import AudioClient  # noqa: E402
from e2e import (  # noqa: E402
    DEV_KEY,
    DEV_SECRET,
    DEV_URL,
    FakeSpeechServer,
    Harness,
    wait_for_log_line,
)

QUESTION = "What is two plus two? Answer in one short sentence."


async def measure_iteration(client: AudioClient, clip: Path) -> float | None:
    """Send one utterance and return the seconds from send to first agent audio.

    A sound that arrives before the utterance finished sending is residual from
    the previous turn, not this response, so it is discarded and the iteration
    reports no measurement rather than a bogus zero.
    """
    await client.clear_capture()
    await client.send_wav(clip)
    send_done = time.monotonic()
    await client.wait_for_audio(timeout=30)
    if client.first_sound_at is None or client.first_sound_at <= send_done:
        return None
    return client.first_sound_at - send_done


async def run(latency_clip: Path, iterations: int, warmup: int, fake_speech: bool) -> dict:
    log_dir = Path(tempfile.mkdtemp(prefix="livekit-omp-latency-"))
    fake_server: FakeSpeechServer | None = None
    extra_env: dict[str, str] = {}
    if fake_speech:
        # Repeat the question so every iteration gets the same deterministic turn.
        fake_server = FakeSpeechServer([QUESTION] * (iterations + warmup + 2))
        await fake_server.start()
        extra_env = {
            "OMP_VOICE_STT_BASE_URL": f"http://127.0.0.1:{fake_server.port}/v1",
            "OMP_VOICE_TTS_BASE_URL": f"http://127.0.0.1:{fake_server.port}/v1",
        }
    harness = Harness(PROJECT / "testdata", log_dir, extra_env)
    await harness.start()
    room = str(uuid.uuid4())
    client: AudioClient | None = None
    latencies: list[float] = []
    try:
        client = AudioClient(DEV_URL, DEV_KEY, DEV_SECRET, room, identity="latency-user")
        await client.connect()
        await wait_for_log_line(harness.agent_log, f"chat_id={room}", 15)
        for i in range(iterations + warmup):
            latency = await measure_iteration(client, latency_clip)
            if latency is not None:
                latencies.append(latency)
            print(f"iteration {i + 1}: {latency if latency is not None else 'no audio'}s", flush=True)
        await client.close()
        client = None
    finally:
        if client is not None:
            await client.close()
        await harness.stop()
        if fake_server is not None:
            await fake_server.stop()

    measured = [x for x in latencies[warmup:] if x is not None]
    dropped = sum(1 for x in latencies[warmup:] if x is None)
    summary: dict = {
        "iterations": len(measured),
        "dropped": dropped,
        "all": [round(x, 3) if x is not None else None for x in latencies],
    }
    if measured:
        measured_sorted = sorted(measured)
        summary["min"] = round(measured_sorted[0], 3)
        summary["median"] = round(statistics.median(measured), 3)
        summary["p95"] = round(measured_sorted[min(len(measured_sorted) - 1, int(0.95 * len(measured_sorted)))], 3)
        summary["max"] = round(measured_sorted[-1], 3)
        summary["mean"] = round(statistics.mean(measured), 3)
    summary["log_dir"] = str(log_dir)
    return summary


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--clip", type=Path, default=PROJECT / "testdata/fake_speech.wav")
    parser.add_argument("--iterations", type=int, default=8)
    parser.add_argument("--warmup", type=int, default=2)
    parser.add_argument("--fake-speech", action="store_true", help="use the deterministic fake STT/TTS")
    args = parser.parse_args()
    summary = asyncio.run(run(args.clip, args.iterations, args.warmup, args.fake_speech))
    print(json.dumps(summary, indent=2))


if __name__ == "__main__":
    main()
