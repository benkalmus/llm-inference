#!/usr/bin/env python3
"""OpenAI-compatible speech cleanup proxy for the local Qwen3-TTS server."""

from __future__ import annotations

import argparse
import json
import re
import sys
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any

DEFAULT_HOST = "0.0.0.0"
DEFAULT_PORT = 8003
DEFAULT_BACKEND = "http://127.0.0.1:9900"
BACKEND_MODEL = "Qwen3-TTS-12Hz-1.7B-CustomVoice"
DEFAULT_VOICE = "ryan"
DEFAULT_LANGUAGE = "en"
DEFAULT_INSTRUCTIONS = "Speak clearly and naturally at a slightly brisk conversational pace, in a steady warm voice."
MODELS_RESPONSE = {
    "object": "list",
    "data": [
        {
            "id": BACKEND_MODEL,
            "object": "model",
            "created": 0,
            "owned_by": "speech.cpp",
        }
    ],
}

QWEN_VOICES = {
    "aiden",
    "dylan",
    "eric",
    "ono_anna",
    "ryan",
    "serena",
    "sohee",
    "uncle_fu",
    "vivian",
}
QWEN_LANGUAGES = {"de", "en", "es", "fr", "it", "ja", "ko", "pt", "ru", "zh"}
PASSTHROUGH_OPTIONS = {
    "seed",
    "max_seconds",
    "do_sample",
    "top_k",
    "top_p",
    "temperature",
    "repetition_penalty",
    "code_predictor_do_sample",
    "code_predictor_top_k",
    "code_predictor_top_p",
    "code_predictor_temperature",
}
FENCE_RE = re.compile(r"```([^\n]*)\n?(.*?)```", re.DOTALL)
IMAGE_RE = re.compile(r"!\[[^\]]*\]\([^)]*\)")
LINK_RE = re.compile(r"\[([^\]]+)\]\([^)]*\)")
URL_RE = re.compile(r"https?://\S+")
HEADING_RE = re.compile(r"(?m)^\s{0,3}#{1,6}\s+")
QUOTE_RE = re.compile(r"(?m)^\s*>\s?")
BULLET_RE = re.compile(r"(?m)^\s*[-*+]\s+")
ORDERED_RE = re.compile(r"(?m)^\s*\d+[.)]\s+")
INLINE_CODE_RE = re.compile(r"`([^`]+)`")
HTML_RE = re.compile(r"<[^>]+>")
EMPHASIS_RE = re.compile(r"[*_~]{1,3}")
CHECKBOX_RE = re.compile(r"\[[ xX]\]\s*")


def _strip_fences(text: str) -> tuple[str, bool, bool]:
    had_code = False
    had_raw = False

    def replace(match: re.Match[str]) -> str:
        nonlocal had_code, had_raw
        info = match.group(1).strip().lower()
        if info.startswith("json"):
            had_raw = True
        else:
            had_code = True
        return "\n"

    return FENCE_RE.sub(replace, text), had_code, had_raw


def _strip_tables(text: str) -> tuple[str, bool]:
    lines = text.splitlines()
    out: list[str] = []
    had_table = False
    i = 0
    while i < len(lines):
        line = lines[i]
        next_line = lines[i + 1] if i + 1 < len(lines) else ""
        if "|" in line and re.match(r"^\s*\|?\s*:?-{3,}", next_line) and "|" in next_line:
            had_table = True
            i += 2
            while i < len(lines) and "|" in lines[i]:
                i += 1
            out.append("")
            continue
        out.append(line)
        i += 1
    return "\n".join(out), had_table


def _strip_raw_json(text: str) -> tuple[str, bool]:
    lines = text.splitlines()
    out: list[str] = []
    had_raw = False
    i = 0
    while i < len(lines):
        stripped = lines[i].strip()
        if stripped.startswith(("{", "[")) and ('":' in stripped or stripped in {"{", "["}):
            had_raw = True
            depth = 0
            while i < len(lines):
                depth += lines[i].count("{") + lines[i].count("[")
                depth -= lines[i].count("}") + lines[i].count("]")
                i += 1
                if depth <= 0:
                    break
            out.append("")
            continue
        out.append(lines[i])
        i += 1
    return "\n".join(out), had_raw


def _clean_inline_code(match: re.Match[str]) -> str:
    token = match.group(1).strip()
    if not token:
        return ""
    looks_like_code = (
        len(token) > 24
        or any(char in token for char in "/\\{}[]=<>|&")
        or bool(re.search(r"[A-Za-z0-9_]\.[A-Za-z0-9_]", token))
    )
    return " the code " if looks_like_code else f" {token} "


def _normalize_text(text: str) -> str:
    text = IMAGE_RE.sub("", text)
    text = LINK_RE.sub(r"\1", text)
    text = URL_RE.sub(" the link ", text)
    text = HEADING_RE.sub("", text)
    text = QUOTE_RE.sub("", text)
    text = BULLET_RE.sub("", text)
    text = ORDERED_RE.sub("", text)
    text = CHECKBOX_RE.sub("", text)
    text = HTML_RE.sub("", text)
    text = INLINE_CODE_RE.sub(_clean_inline_code, text)
    text = EMPHASIS_RE.sub("", text)
    text = text.replace("`", "")
    text = re.sub(r"\s+", " ", text)
    text = re.sub(r"\s+([,.!?;:])", r"\1", text)
    text = re.sub(r"([.!?])(?=[A-Za-z])", r"\1 ", text)
    return text.strip()


def sanitize_speech_text(text: str) -> str:
    """Turn markdown-heavy assistant output into speakable prose."""
    if not text:
        return ""

    cleaned, had_code, had_raw = _strip_fences(text)
    cleaned, had_tables = _strip_tables(cleaned)
    cleaned, had_json = _strip_raw_json(cleaned)
    had_raw = had_raw or had_json
    cleaned = _normalize_text(cleaned)

    if cleaned:
        return cleaned
    if had_tables:
        return "I've put the results in a table in the reply."
    if had_raw:
        return "I've put the raw output in the reply."
    if had_code:
        return "I've put the code in the reply."
    return ""


def normalize_request(payload: dict[str, Any]) -> dict[str, Any]:
    """Validate and map one speech request onto the Qwen3-TTS backend."""
    raw_input = payload.get("input")
    if not isinstance(raw_input, str):
        raise ValueError("input must be a string")
    text = sanitize_speech_text(raw_input)
    if not text:
        raise ValueError("input has no speakable text")

    voice = payload.get("voice")
    if voice not in QWEN_VOICES:
        voice = DEFAULT_VOICE

    language = payload.get("language")
    if not isinstance(language, str) or language.split("-")[0].lower() not in QWEN_LANGUAGES:
        language = DEFAULT_LANGUAGE

    instructions = payload.get("instructions")
    if not isinstance(instructions, str) or not instructions.strip():
        instructions = DEFAULT_INSTRUCTIONS

    response_format = payload.get("response_format", "wav")
    if response_format not in {"wav", "pcm"}:
        response_format = "wav"

    request: dict[str, Any] = {
        "input": text,
        "model": BACKEND_MODEL,
        "voice": voice,
        "language": language,
        "instructions": instructions.strip(),
        "response_format": response_format,
    }
    if response_format == "pcm" and payload.get("stream_format") == "sse":
        request["stream_format"] = "sse"
    for key in PASSTHROUGH_OPTIONS:
        if key in payload:
            request[key] = payload[key]
    return request


class SpeechProxyHandler(BaseHTTPRequestHandler):
    backend_url = DEFAULT_BACKEND

    def log_message(self, fmt: str, *args: Any) -> None:
        print(f"{self.address_string()} - {fmt % args}", file=sys.stderr, flush=True)

    def _send_json(self, status: int, payload: dict[str, Any]) -> None:
        body = json.dumps(payload).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _send_error(self, status: int, message: str) -> None:
        self._send_json(status, {"error": {"message": message, "type": "invalid_request_error"}})

    def _forward(self, method: str, path: str, payload: dict[str, Any] | None = None) -> None:
        url = f"{self.backend_url.rstrip('/')}{path}"
        data = None if payload is None else json.dumps(payload).encode("utf-8")
        headers = {} if payload is None else {"Content-Type": "application/json"}
        request = urllib.request.Request(url, data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(request, timeout=180) as response:
                self._relay(response.status, response.headers, response.read())
        except urllib.error.HTTPError as exc:
            self._relay(exc.code, exc.headers, exc.read())
        except Exception as exc:
            self._send_error(502, f"speech backend unavailable: {exc}")

    def _relay(self, status: int, headers: Any, body: bytes) -> None:
        self.send_response(status)
        for name in ("Content-Type", "X-Sample-Rate", "X-Speech-Seed", "X-Speech-Stop"):
            value = headers.get(name)
            if value is not None:
                self.send_header(name, value)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self) -> None:
        path = self.path.split("?", 1)[0]
        if path == "/health":
            self._send_json(200, {"status": "ok"})
            return
        if path in {"/v1/models", "/v1/models/"}:
            self._send_json(200, MODELS_RESPONSE)
            return
        self._send_error(404, "not found")

    def do_POST(self) -> None:
        if self.path not in {"/v1/audio/speech", "/v1/audio/speech/"}:
            self._send_error(404, "not found")
            return
        try:
            length = int(self.headers.get("Content-Length", "0"))
            payload = json.loads(self.rfile.read(length))
            request = normalize_request(payload)
        except (ValueError, json.JSONDecodeError) as exc:
            self._send_error(400, str(exc))
            return
        self._forward("POST", "/v1/audio/speech", request)


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--host", default=DEFAULT_HOST)
    parser.add_argument("--port", type=int, default=DEFAULT_PORT)
    parser.add_argument("--backend", default=DEFAULT_BACKEND)
    return parser.parse_args()


def main() -> None:
    args = parse_args()
    SpeechProxyHandler.backend_url = args.backend
    server = ThreadingHTTPServer((args.host, args.port), SpeechProxyHandler)
    print(
        f"speech proxy listening on http://{args.host}:{args.port} -> {args.backend}",
        file=sys.stderr,
        flush=True,
    )
    server.serve_forever()


if __name__ == "__main__":
    main()
