#!/usr/bin/env python3
"""Chat Completions adapter that gives the HF voice server one persistent OMP session."""

from __future__ import annotations

import argparse
import json
import sys
import threading
import time
import traceback
import uuid
from collections.abc import Callable, Sequence
from dataclasses import dataclass
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any, Literal

from omp_rpc import (
    DEFAULT_ABORT_TIMEOUT_S,
    DEFAULT_COMMAND_TIMEOUT_S,
    DEFAULT_HEARTBEAT_INTERVAL_S,
    DEFAULT_START_TIMEOUT_S,
    OmpProcessError,
    OmpRpcError,
    OmpRpcProcess,
)

DEFAULT_HOST = "127.0.0.1"
DEFAULT_PORT = 8766
DEFAULT_MODEL_NAME = "omp"
WARMUP_SYSTEM_PROMPT = "You are a helpful assistant"
WARMUP_USER_MESSAGE = "Hello"
WARMUP_REPLY = "Hello!"
EMPTY_REPLY = "Done."
VOICE_PROMPT = (
    "You are speaking aloud in a live voice conversation. "
    "Answer in short, plain sentences that sound natural when read aloud. "
    "Do not read out tool output, code blocks, tables, or file contents unless the user explicitly asks for them. "
    "After using tools, give only the short final answer the user needs to hear."
)
COMPACTION_MARKER = "conversation memory compressor"
COMPACTION_START = "--- CONVERSATION START ---"
COMPACTION_END = "--- CONVERSATION END ---"


class RequestError(ValueError):
    """The incoming Chat Completions request is invalid."""


class ClientDisconnected(Exception):
    """The downstream HTTP client closed its streaming connection."""


@dataclass(frozen=True)
class ChatRequest:
    model: str
    stream: bool
    include_usage: bool
    kind: Literal["warmup", "compaction", "chat"]
    users: tuple[str, ...] = ()
    compaction_prompt: str = ""


def content_text(content: Any) -> str:
    """Return the text carried by a Chat Completions message content value."""
    if isinstance(content, str):
        return content
    if not isinstance(content, list):
        return ""
    parts: list[str] = []
    for part in content:
        if not isinstance(part, dict) or part.get("type") not in {"text", "input_text", "output_text"}:
            continue
        text = part.get("text")
        if isinstance(text, str):
            parts.append(text)
    return "\n".join(parts)


def _message_texts(messages: Sequence[Any], role: str) -> list[str]:
    texts: list[str] = []
    for message in messages:
        if not isinstance(message, dict) or message.get("role") != role:
            continue
        text = content_text(message.get("content")).strip()
        if text:
            texts.append(text)
    return texts


def extract_user_messages(messages: Sequence[Any]) -> list[str]:
    """Return non-empty user message texts in conversation order."""
    return _message_texts(messages, "user")


def _system_text(messages: Sequence[Any]) -> str:
    return "\n".join(_message_texts(messages, "system") + _message_texts(messages, "developer"))


def is_warmup_request(messages: Sequence[Any]) -> bool:
    """Return whether messages match HF's Chat Completions warmup probe."""
    if len(messages) != 2:
        return False
    first, second = messages
    if not isinstance(first, dict) or not isinstance(second, dict):
        return False
    return (
        first.get("role") in {"system", "developer"}
        and second.get("role") == "user"
        and content_text(first.get("content")).strip() == WARMUP_SYSTEM_PROMPT
        and content_text(second.get("content")).strip() == WARMUP_USER_MESSAGE
    )


def is_compaction_request(messages: Sequence[Any]) -> bool:
    """Return whether messages are HF's background history-compaction prompt."""
    return COMPACTION_MARKER in _system_text(messages).lower()


def continuation_prompt(previous: Sequence[str], current: Sequence[str]) -> str | None:
    """Return the new user text to send to a continuing session, or None to start a new one."""
    if not previous or not current:
        return None
    if len(current) > len(previous) and list(current[: len(previous)]) == list(previous):
        return "\n\n".join(current[len(previous) :])
    if len(current) != len(previous):
        return None
    if current[-1] == previous[-1]:
        return previous[-1]
    if len(previous) > 1 and list(current[:-1]) == list(previous[:-1]):
        return current[-1]
    return None


def _transcript_body(prompt: str) -> str:
    start = prompt.find(COMPACTION_START)
    if start == -1:
        return prompt
    start += len(COMPACTION_START)
    end = prompt.find(COMPACTION_END, start)
    return prompt[start:end] if end != -1 else prompt[start:]


def local_compaction_summary(prompt: str) -> str:
    """Return a deterministic JSON memory summary for HF's background compactor."""
    user_lines: list[str] = []
    assistant_lines: list[str] = []
    for raw in _transcript_body(prompt).splitlines():
        line = raw.strip()
        lower = line.lower()
        if lower.startswith("user:"):
            user_lines.append(line.split(":", 1)[1].strip())
        elif lower.startswith("assistant:"):
            assistant_lines.append(line.split(":", 1)[1].strip())

    def clip(lines: list[str], fallback: str) -> str:
        text = " ".join(part for part in lines if part).strip()
        if not text:
            return fallback
        return text[-2000:] if len(text) > 2000 else text

    return json.dumps(
        {
            "user_summary": clip(user_lines, "No user messages were recorded."),
            "assistant_summary": clip(assistant_lines, "No assistant messages were recorded."),
        },
        ensure_ascii=False,
    )


def parse_chat_request(payload: Any, default_model: str = DEFAULT_MODEL_NAME) -> ChatRequest:
    """Validate a Chat Completions JSON request and classify its purpose."""
    if not isinstance(payload, dict):
        raise RequestError("request body must be a JSON object")
    messages = payload.get("messages")
    if not isinstance(messages, list) or not messages:
        raise RequestError("messages must be a non-empty list")
    model = payload.get("model")
    if not isinstance(model, str) or not model.strip():
        model = default_model
    stream = bool(payload.get("stream"))
    stream_options = payload.get("stream_options")
    include_usage = isinstance(stream_options, dict) and bool(stream_options.get("include_usage"))
    if not stream and is_warmup_request(messages):
        return ChatRequest(model, stream, include_usage, "warmup")
    if is_compaction_request(messages):
        prompt = "\n\n".join(_message_texts(messages, "user"))
        return ChatRequest(model, stream, include_usage, "compaction", (), prompt)
    users = tuple(extract_user_messages(messages))
    if not users:
        raise RequestError("messages must include a non-empty user message")
    return ChatRequest(model, stream, include_usage, "chat", users)


def _completion_id() -> str:
    return f"chatcmpl-{uuid.uuid4().hex}"


def completion_payload(text: str, model: str) -> dict[str, Any]:
    """Build a non-streaming Chat Completions response."""
    return {
        "id": _completion_id(),
        "object": "chat.completion",
        "created": int(time.time()),
        "model": model,
        "choices": [
            {"index": 0, "message": {"role": "assistant", "content": text}, "finish_reason": "stop"}
        ],
        "usage": {"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0},
    }


def completion_chunks(text: str, model: str, *, include_usage: bool) -> list[dict[str, Any]]:
    """Build the streaming Chat Completions chunks for one completed reply."""
    completion_id = _completion_id()
    created = int(time.time())

    def chunk(delta: dict[str, Any], finish_reason: str | None = None) -> dict[str, Any]:
        return {
            "id": completion_id,
            "object": "chat.completion.chunk",
            "created": created,
            "model": model,
            "choices": [{"index": 0, "delta": delta, "finish_reason": finish_reason}],
        }

    chunks = [
        chunk({"role": "assistant"}),
        chunk({"content": text}),
        chunk({}, "stop"),
    ]
    if include_usage:
        chunks.append(
            {
                "id": completion_id,
                "object": "chat.completion.chunk",
                "created": created,
                "model": model,
                "choices": [],
                "usage": {"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0},
            }
        )
    return chunks


class OmpAgent:
    """Serializes Chat Completions turns onto one persistent OMP process."""

    def __init__(
        self,
        command: Sequence[str],
        *,
        cwd: Path | None = None,
        process_factory: Callable[..., Any] = OmpRpcProcess,
        heartbeat_interval_s: float = DEFAULT_HEARTBEAT_INTERVAL_S,
        start_timeout_s: float = DEFAULT_START_TIMEOUT_S,
        command_timeout_s: float = DEFAULT_COMMAND_TIMEOUT_S,
        abort_timeout_s: float = DEFAULT_ABORT_TIMEOUT_S,
    ) -> None:
        self._command = list(command)
        self._cwd = cwd
        self._process_factory = process_factory
        self._heartbeat_interval_s = heartbeat_interval_s
        self._start_timeout_s = start_timeout_s
        self._command_timeout_s = command_timeout_s
        self._abort_timeout_s = abort_timeout_s
        self._lock = threading.Lock()
        self._process: Any | None = None
        self._last_users: list[str] = []

    def _new_process(self) -> Any:
        return self._process_factory(
            self._command,
            cwd=self._cwd,
            heartbeat_interval_s=self._heartbeat_interval_s,
            start_timeout_s=self._start_timeout_s,
            command_timeout_s=self._command_timeout_s,
            abort_timeout_s=self._abort_timeout_s,
        )

    def _discard_process(self) -> None:
        process = self._process
        self._process = None
        if process is None:
            return
        try:
            process.close()
        except OmpRpcError as exc:
            print(f"omp-proxy: error closing OMP process: {exc}", file=sys.stderr, flush=True)

    def _ensure_process(self) -> None:
        if self._process is not None and self._process.is_alive():
            return
        self._discard_process()
        self._last_users = []
        process = self._new_process()
        try:
            process.start()
        except BaseException:
            try:
                process.close()
            except OmpRpcError:
                pass
            raise
        self._process = process

    def _restart_process(self) -> None:
        self._discard_process()
        self._last_users = []
        self._ensure_process()

    def start(self) -> None:
        """Start the persistent OMP process eagerly."""
        with self._lock:
            self._ensure_process()

    def _acquire_lock(self, on_wait: Callable[[], None] | None) -> None:
        if on_wait is None:
            self._lock.acquire()
            return
        while not self._lock.acquire(timeout=self._heartbeat_interval_s):
            on_wait()

    def complete(self, users: Sequence[str], on_wait: Callable[[], None] | None = None) -> str:
        """Send new user text to OMP and return the final assistant reply."""
        current_users = list(users)
        if not current_users:
            raise RequestError("messages must include a non-empty user message")
        self._acquire_lock(on_wait)
        try:
            self._ensure_process()
            prompt = continuation_prompt(self._last_users, current_users)
            if prompt is None:
                if self._last_users:
                    self._restart_process()
                prompt = current_users[-1]
            try:
                reply = self._process.prompt(prompt, on_wait=on_wait)
            except OmpProcessError:
                self._discard_process()
                raise
            self._last_users = current_users
            return reply
        finally:
            self._lock.release()

    def is_alive(self) -> bool:
        process = self._process
        return bool(process is not None and process.is_alive())

    def close(self) -> None:
        """Stop the persistent OMP process."""
        self._lock.acquire()
        try:
            self._discard_process()
        finally:
            self._lock.release()


class OmpProxyService:
    """Classifies requests and routes chat turns through OmpAgent."""

    def __init__(self, agent: OmpAgent, default_model: str = DEFAULT_MODEL_NAME) -> None:
        self.agent = agent
        self.default_model = default_model

    def health(self) -> tuple[int, dict[str, Any]]:
        ready = self.agent.is_alive()
        return (
            (200 if ready else 503),
            {"status": "ok" if ready else "degraded", "omp": "ready" if ready else "unavailable"},
        )

    def models(self) -> dict[str, Any]:
        return {
            "object": "list",
            "data": [
                {
                    "id": self.default_model,
                    "object": "model",
                    "created": 0,
                    "owned_by": "omp",
                }
            ],
        }

    def generate(self, request: ChatRequest, on_wait: Callable[[], None] | None = None) -> str:
        """Return the assistant text for a classified request."""
        if request.kind == "warmup":
            return WARMUP_REPLY
        if request.kind == "compaction":
            return local_compaction_summary(request.compaction_prompt)
        reply = self.agent.complete(request.users, on_wait=on_wait).strip()
        return reply or EMPTY_REPLY


class OmpProxyHandler(BaseHTTPRequestHandler):
    service: OmpProxyService
    protocol_version = "HTTP/1.1"

    def log_message(self, fmt: str, *args: Any) -> None:
        print(f"{self.address_string()} - {fmt % args}", file=sys.stderr, flush=True)

    def _send_json(self, status: int, payload: dict[str, Any]) -> None:
        body = json.dumps(payload).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Connection", "close")
        self.end_headers()
        self.wfile.write(body)
        self.wfile.flush()
        self.close_connection = True

    def _send_error(self, status: int, message: str, error_type: str = "invalid_request_error") -> None:
        self._send_json(status, {"error": {"message": message, "type": error_type}})

    def _write_sse(self, payload: dict[str, Any]) -> None:
        encoded = json.dumps(payload, separators=(",", ":"), ensure_ascii=False)
        self.wfile.write(f"data: {encoded}\n\n".encode("utf-8"))
        self.wfile.flush()

    def _keepalive(self) -> None:
        try:
            self.wfile.write(b": keepalive\n\n")
            self.wfile.flush()
        except OSError as exc:
            raise ClientDisconnected() from exc

    def _write_stream_error(self, message: str) -> None:
        try:
            self._write_sse({"error": {"message": message, "type": "server_error"}})
            self.wfile.write(b"data: [DONE]\n\n")
            self.wfile.flush()
        except OSError:
            return

    def _read_request(self) -> ChatRequest:
        length_header = self.headers.get("Content-Length")
        if length_header is None:
            raise RequestError("Content-Length header is required")
        try:
            length = int(length_header)
        except ValueError as exc:
            raise RequestError("Content-Length must be an integer") from exc
        if length < 0:
            raise RequestError("Content-Length must not be negative")
        raw_body = self.rfile.read(length)
        try:
            payload = json.loads(raw_body.decode("utf-8"))
        except (UnicodeDecodeError, json.JSONDecodeError) as exc:
            raise RequestError(f"request body is not valid JSON: {exc}") from exc
        return parse_chat_request(payload, self.service.default_model)

    def _stream_request(self, request: ChatRequest) -> None:
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-cache")
        self.send_header("Connection", "close")
        self.send_header("X-Accel-Buffering", "no")
        self.end_headers()
        self.wfile.flush()
        self.close_connection = True
        try:
            text = self.service.generate(request, on_wait=self._keepalive)
        except ClientDisconnected:
            return
        except OmpRpcError as exc:
            self._write_stream_error(str(exc))
            return
        except Exception as exc:
            traceback.print_exc()
            self._write_stream_error(str(exc))
            return
        try:
            for chunk in completion_chunks(text, request.model, include_usage=request.include_usage):
                self._write_sse(chunk)
            self.wfile.write(b"data: [DONE]\n\n")
            self.wfile.flush()
        except OSError:
            return

    def _nonstream_request(self, request: ChatRequest) -> None:
        try:
            text = self.service.generate(request)
        except ClientDisconnected:
            return
        except OmpRpcError as exc:
            self._send_error(502, str(exc), "server_error")
            return
        except Exception as exc:
            traceback.print_exc()
            self._send_error(500, str(exc), "server_error")
            return
        self._send_json(200, completion_payload(text, request.model))

    def do_GET(self) -> None:
        path = self.path.split("?", 1)[0]
        if path == "/health":
            status, payload = self.service.health()
            self._send_json(status, payload)
            return
        if path in {"/v1/models", "/v1/models/"}:
            self._send_json(200, self.service.models())
            return
        self._send_error(404, "not found", "not_found_error")

    def do_POST(self) -> None:
        if self.path not in {"/v1/chat/completions", "/v1/chat/completions/"}:
            self._send_error(404, "not found", "not_found_error")
            return
        try:
            request = self._read_request()
        except RequestError as exc:
            self._send_error(400, str(exc))
            return
        if request.stream:
            self._stream_request(request)
        else:
            self._nonstream_request(request)


def build_omp_command(
    omp_bin: str,
    *,
    omp_cwd: str,
    omp_model: str = "",
    voice_prompt: str = VOICE_PROMPT,
) -> list[str]:
    """Build the OMP RPC command with full tool access and voice instructions."""
    command = [
        omp_bin,
        "--mode",
        "rpc",
        "--no-session",
        "--auto-approve",
        "--allow-home",
        "--cwd",
        omp_cwd,
    ]
    if omp_model:
        command += ["--model", omp_model]
    if voice_prompt:
        command += ["--append-system-prompt", voice_prompt]
    return command


def create_server(host: str, port: int, service: OmpProxyService) -> ThreadingHTTPServer:
    """Create the threaded HTTP server bound to OmpProxyHandler and service."""
    handler = type("BoundOmpProxyHandler", (OmpProxyHandler,), {"service": service})
    return ThreadingHTTPServer((host, port), handler)


def _build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description="Chat Completions adapter for a persistent OMP session")
    parser.add_argument("--host", default=DEFAULT_HOST, help="Bind address (default loopback only)")
    parser.add_argument("--port", type=int, default=DEFAULT_PORT)
    parser.add_argument("--omp-bin", default="omp", help="OMP executable")
    parser.add_argument("--omp-model", default="", help="Optional OMP model flag; empty uses OMP settings")
    parser.add_argument("--omp-cwd", default=str(Path.home()), help="Working directory for the OMP session")
    parser.add_argument("--voice-prompt", default=VOICE_PROMPT, help="System prompt appended to every OMP session")
    parser.add_argument("--model-name", default=DEFAULT_MODEL_NAME, help="Model id advertised by /v1/models")
    parser.add_argument(
        "--heartbeat-interval",
        type=float,
        default=DEFAULT_HEARTBEAT_INTERVAL_S,
        help="Seconds between SSE keepalives and abort checks while OMP works",
    )
    return parser


def main(argv: Sequence[str] | None = None) -> int:
    args = _build_parser().parse_args(argv)
    if args.heartbeat_interval <= 0:
        raise SystemExit("--heartbeat-interval must be positive")
    command = build_omp_command(
        args.omp_bin,
        omp_cwd=args.omp_cwd,
        omp_model=args.omp_model,
        voice_prompt=args.voice_prompt,
    )
    agent = OmpAgent(
        command,
        cwd=Path(args.omp_cwd),
        heartbeat_interval_s=args.heartbeat_interval,
    )
    try:
        agent.start()
    except OmpRpcError as exc:
        print(f"omp-proxy: OMP did not start yet; requests will retry: {exc}", file=sys.stderr, flush=True)
    service = OmpProxyService(agent, default_model=args.model_name)
    server = create_server(args.host, args.port, service)
    print(
        f"omp-proxy: listening on http://{args.host}:{args.port}/v1 with OMP {args.omp_bin}",
        file=sys.stderr,
        flush=True,
    )
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        server.server_close()
        agent.close()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
