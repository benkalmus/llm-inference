#!/usr/bin/env python3
from __future__ import annotations

import argparse
import json
import urllib.request
from pathlib import Path

TTS_URL = "http://127.0.0.1:8003/v1/audio/speech"

CLIPS = {
    "hello": "What is two plus two? Please answer in one short sentence.",
    "task": (
        "Use the omp task tool to run the shell command sleep 12 then printf zebra. "
        "Tell me the exact output when it finishes."
    ),
    "unrelated": "While that runs, what color is the sky? Answer in one short sentence.",
    "resume": (
        "Call the omp task tool and ask the OMP session to repeat the exact token it printed in the previous task."
    ),
    "cancel_start": (
        "Use the omp task tool to run the shell command sleep 20 then printf late-token. "
        "Do not wait for it."
    ),
    "cancel": "Cancel the background task now.",
    "steer": "Keep it short and focus only on the final token.",
}


def synthesize(text: str, path: Path) -> None:
    payload = {
        "model": "Qwen3-TTS-12Hz-1.7B-CustomVoice",
        "voice": "ryan",
        "input": text,
        "response_format": "wav",
    }
    request = urllib.request.Request(
        TTS_URL,
        data=json.dumps(payload).encode(),
        headers={"Content-Type": "application/json"},
        method="POST",
    )
    with urllib.request.urlopen(request, timeout=180) as response:
        data = response.read()
    if not data.startswith(b"RIFF"):
        raise RuntimeError(f"TTS response is not WAV: {data[:80]!r}")
    path.write_bytes(data)
    print(f"wrote {path} ({len(data)} bytes)")


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--out-dir", type=Path, required=True)
    parser.add_argument("--only", action="append", choices=sorted(CLIPS))
    args = parser.parse_args()
    args.out_dir.mkdir(parents=True, exist_ok=True)
    names = args.only or sorted(CLIPS)
    for name in names:
        synthesize(CLIPS[name], args.out_dir / f"{name}.wav")


if __name__ == "__main__":
    main()
