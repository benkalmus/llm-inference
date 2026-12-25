#!/usr/bin/env python3
"""Minimal OMP RPC client for the chat-completions adapter."""

from __future__ import annotations

import base64
import binascii
import collections
import json
import queue
import subprocess
import sys
import threading
import time
from collections.abc import Callable, Mapping, Sequence
from pathlib import Path
from typing import Any

DEFAULT_START_TIMEOUT_S = 30.0
DEFAULT_COMMAND_TIMEOUT_S = 10.0
DEFAULT_ABORT_TIMEOUT_S = 5.0
DEFAULT_HEARTBEAT_INTERVAL_S = 5.0
MAX_REASSEMBLED_BYTES = 64 * 1024 * 1024
PASSIVE_UI_METHODS = frozenset(
    {"notify", "setStatus", "setWidget", "setTitle", "set_editor_text", "open_url", "cancel"}
)


class OmpRpcError(RuntimeError):
    """Base error for OMP RPC failures."""


class OmpProcessError(OmpRpcError):
    """The OMP RPC process could not start, stopped, or broke protocol."""


class OmpPromptError(OmpRpcError):
    """OMP reported a prompt failure."""


class OmpAborted(OmpRpcError):
    """OMP aborted the active prompt."""


def extract_assistant_text(message: Mapping[str, Any]) -> str | None:
    """Return visible assistant text blocks, excluding thinking, tool calls, and images."""
    if message.get("role") != "assistant":
        return None
    content = message.get("content")
    if isinstance(content, str):
        return content if content.strip() else None
    if not isinstance(content, list):
        return None
    fragments: list[str] = []
    for block in content:
        if not isinstance(block, dict) or block.get("type") != "text":
            continue
        text = block.get("text")
        if isinstance(text, str):
            fragments.append(text)
    joined = "".join(fragments)
    return joined if joined.strip() else None


class _ChunkDecoder:
    """Reassembles protocol-v2 rpc_chunk frames into one decoded JSON object."""

    def __init__(self) -> None:
        self._chunk_id: str | None = None
        self._count = 0
        self._byte_length = 0
        self._next_index = 0
        self._parts: list[bytes] = []

    def _reset(self) -> None:
        self._chunk_id = None
        self._count = 0
        self._byte_length = 0
        self._next_index = 0
        self._parts = []

    def push(self, frame: Mapping[str, Any]) -> dict[str, Any] | None:
        """Return a complete frame, or None while an rpc_chunk run is incomplete."""
        if frame.get("type") != "rpc_chunk":
            if self._chunk_id is not None:
                self._reset()
                raise OmpProcessError("RPC chunk sequence was interrupted")
            return dict(frame)
        try:
            return self._push_chunk(frame)
        except (KeyError, TypeError, ValueError, binascii.Error) as exc:
            self._reset()
            raise OmpProcessError(f"invalid RPC chunk: {exc}") from exc

    def _push_chunk(self, frame: Mapping[str, Any]) -> dict[str, Any] | None:
        chunk_id = frame["chunkId"]
        index = frame["index"]
        count = frame["count"]
        byte_length = frame["byteLength"]
        data = frame["data"]
        if not isinstance(chunk_id, str) or not chunk_id or len(chunk_id) > 128:
            raise ValueError("invalid chunkId")
        if not _is_int(index) or not _is_int(count) or not _is_int(byte_length):
            raise ValueError("chunk indices and lengths must be integers")
        if not isinstance(data, str) or count <= 0 or byte_length <= 0:
            raise ValueError("invalid chunk metadata")
        if byte_length > MAX_REASSEMBLED_BYTES:
            raise ValueError("chunked frame exceeds the 64 MiB limit")
        if self._chunk_id is None:
            if index != 0:
                raise ValueError("chunk run does not start at index 0")
            self._chunk_id = chunk_id
            self._count = count
            self._byte_length = byte_length
        elif (
            chunk_id != self._chunk_id
            or index != self._next_index
            or count != self._count
            or byte_length != self._byte_length
        ):
            raise ValueError("chunk run is out of order")
        self._parts.append(base64.b64decode(data, validate=True))
        self._next_index += 1
        if self._next_index < self._count:
            return None
        payload = b"".join(self._parts)
        if len(payload) != self._byte_length:
            raise ValueError("reassembled length does not match byteLength")
        self._reset()
        decoded = json.loads(payload.decode("utf-8"))
        if not isinstance(decoded, dict):
            raise ValueError("reassembled content is not a JSON object")
        return decoded


def _is_int(value: object) -> bool:
    return isinstance(value, int) and not isinstance(value, bool)


class OmpRpcProcess:
    """Drives one long-lived `omp --mode rpc` process over stdin/stdout."""

    def __init__(
        self,
        command: Sequence[str],
        *,
        cwd: Path | None = None,
        env: Mapping[str, str] | None = None,
        start_timeout_s: float = DEFAULT_START_TIMEOUT_S,
        command_timeout_s: float = DEFAULT_COMMAND_TIMEOUT_S,
        abort_timeout_s: float = DEFAULT_ABORT_TIMEOUT_S,
        heartbeat_interval_s: float = DEFAULT_HEARTBEAT_INTERVAL_S,
        log_prefix: str = "omp",
    ) -> None:
        self._command = [str(part) for part in command]
        self._cwd = cwd
        self._env = dict(env) if env is not None else None
        self._start_timeout_s = start_timeout_s
        self._command_timeout_s = command_timeout_s
        self._abort_timeout_s = abort_timeout_s
        self._heartbeat_interval_s = heartbeat_interval_s
        self._log_prefix = log_prefix
        self._proc: subprocess.Popen[str] | None = None
        self._write_lock = threading.Lock()
        self._response_lock = threading.Lock()
        self._pending_responses: dict[str, queue.Queue[dict[str, Any] | BaseException]] = {}
        self._state_lock = threading.Lock()
        self._active_events: queue.Queue[dict[str, Any] | BaseException] | None = None
        self._active_prompt_id: str | None = None
        self._ready_event = threading.Event()
        self._ready_frame: dict[str, Any] | None = None
        self._closed_error: OmpProcessError | None = None
        self._settle_condition = threading.Condition()
        self._needs_settle = False
        self._request_counter = 0
        self._stderr_lines: collections.deque[str] = collections.deque(maxlen=20)
        self._threads: list[threading.Thread] = []

    def _log(self, message: str) -> None:
        print(f"{self._log_prefix}: {message}", file=sys.stderr, flush=True)

    def start(self) -> None:
        """Spawn OMP, wait for its ready frame, and negotiate protocol v2 when available."""
        if self._proc is not None:
            raise OmpProcessError("OMP RPC process is already started")
        try:
            self._proc = subprocess.Popen(
                self._command,
                stdin=subprocess.PIPE,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                encoding="utf-8",
                errors="replace",
                bufsize=1,
                cwd=self._cwd,
                env=self._env,
            )
        except OSError as exc:
            raise OmpProcessError(f"could not start OMP RPC process: {exc}") from exc
        self._start_reader(self._proc)
        if not self._ready_event.wait(self._start_timeout_s):
            self._terminate()
            raise OmpProcessError(f"OMP RPC process did not become ready within {self._start_timeout_s:.1f}s")
        if self._closed_error is not None:
            raise self._closed_error
        if self._ready_frame is None:
            raise OmpProcessError("OMP RPC process closed before sending its ready frame")
        self._negotiate_protocol()

    def _start_reader(self, proc: subprocess.Popen[str]) -> None:
        stdout_thread = threading.Thread(target=self._read_stdout, args=(proc,), daemon=True, name="omp-rpc-stdout")
        stderr_thread = threading.Thread(target=self._read_stderr, args=(proc,), daemon=True, name="omp-rpc-stderr")
        self._threads = [stdout_thread, stderr_thread]
        stdout_thread.start()
        stderr_thread.start()

    def _read_stderr(self, proc: subprocess.Popen[str]) -> None:
        stream = proc.stderr
        if stream is None:
            return
        try:
            for line in stream:
                text = line.rstrip()
                if not text:
                    continue
                with self._state_lock:
                    self._stderr_lines.append(text)
                self._log(text)
        except (OSError, ValueError):
            return
        finally:
            try:
                stream.close()
            except OSError:
                pass

    def _read_stdout(self, proc: subprocess.Popen[str]) -> None:
        stream = proc.stdout
        decoder = _ChunkDecoder()
        try:
            if stream is None:
                return
            for raw in stream:
                line = raw.strip()
                if not line:
                    continue
                try:
                    frame = json.loads(line)
                except json.JSONDecodeError:
                    self._log(f"ignoring invalid JSON frame: {line[:120]}")
                    continue
                if not isinstance(frame, dict):
                    continue
                try:
                    decoded = decoder.push(frame)
                except OmpProcessError as exc:
                    self._log(str(exc))
                    proc.terminate()
                    break
                if decoded is not None:
                    self._handle_frame(decoded)
        except (OSError, ValueError) as exc:
            if self._closed_error is None:
                self._log(f"stdout reader failed: {exc}")
        finally:
            try:
                return_code = proc.wait()
            except OSError:
                return_code = -1
            self._mark_closed(OmpProcessError(self._exit_message(return_code)))
            if stream is not None:
                try:
                    stream.close()
                except OSError:
                    pass

    def _exit_message(self, return_code: int) -> str:
        with self._state_lock:
            tail = list(self._stderr_lines)[-3:]
        message = f"OMP RPC process exited with code {return_code}"
        if tail:
            message = f"{message}: {tail[-1]}"
        return message

    def _negotiate_protocol(self) -> None:
        supported = self._ready_frame.get("supportedProtocolVersions", []) if self._ready_frame else []
        if not isinstance(supported, list) or 2 not in supported:
            return
        try:
            response = self._request("negotiate_protocol", timeout=self._command_timeout_s, protocolVersion=2)
        except OmpProcessError as exc:
            self._log(f"protocol v2 negotiation failed, continuing with v1: {exc}")
            return
        if not response.get("success"):
            self._log("protocol v2 negotiation rejected, continuing with v1")

    def _request(
        self,
        command: str,
        *,
        timeout: float | None = None,
        request_id: str | None = None,
        **fields: Any,
    ) -> dict[str, Any]:
        request_id = request_id or self._next_id(command)
        response_queue: queue.Queue[dict[str, Any] | BaseException] = queue.Queue(maxsize=1)
        with self._response_lock:
            self._pending_responses[request_id] = response_queue
        try:
            self._send({"id": request_id, "type": command, **fields})
            try:
                response = response_queue.get(timeout=timeout if timeout is not None else self._command_timeout_s)
            except queue.Empty as exc:
                raise OmpProcessError(f"timed out waiting for OMP {command} response") from exc
            if isinstance(response, BaseException):
                raise response
            return response
        finally:
            with self._response_lock:
                self._pending_responses.pop(request_id, None)

    def _next_id(self, prefix: str) -> str:
        with self._state_lock:
            self._request_counter += 1
            return f"{prefix}-{self._request_counter}"

    def _send(self, frame: Mapping[str, Any]) -> None:
        proc = self._proc
        if proc is None or proc.stdin is None:
            raise OmpProcessError("OMP RPC process is not running")
        encoded = json.dumps(frame, separators=(",", ":"), ensure_ascii=False) + "\n"
        try:
            with self._write_lock:
                proc.stdin.write(encoded)
                proc.stdin.flush()
        except (BrokenPipeError, OSError, ValueError) as exc:
            raise OmpProcessError(f"could not write to OMP RPC process: {exc}") from exc

    def _handle_frame(self, frame: dict[str, Any]) -> None:
        frame_type = frame.get("type")
        if frame_type == "ready":
            self._ready_frame = frame
            self._ready_event.set()
            return
        if frame_type == "response":
            self._deliver_response(frame)
            return
        if frame_type == "extension_ui_request":
            self._answer_ui_request(frame)
            return
        if frame_type == "session_settled":
            with self._settle_condition:
                self._needs_settle = False
                self._settle_condition.notify_all()
            return
        with self._state_lock:
            active = self._active_events
            prompt_id = self._active_prompt_id
        if active is None:
            return
        if frame_type == "prompt_result":
            if frame.get("id") != prompt_id:
                return
            if not frame.get("sessionSettled", True):
                with self._settle_condition:
                    self._needs_settle = True
        active.put_nowait(frame)
        if frame_type == "prompt_result":
            self._clear_active_prompt(active)

    def _deliver_response(self, frame: dict[str, Any]) -> None:
        request_id = frame.get("id")
        if not isinstance(request_id, str):
            return
        with self._response_lock:
            response_queue = self._pending_responses.pop(request_id, None)
        if response_queue is not None:
            try:
                response_queue.put_nowait(frame)
            except queue.Full:
                pass

    def _answer_ui_request(self, frame: dict[str, Any]) -> None:
        method = frame.get("method")
        if method in PASSIVE_UI_METHODS:
            return
        request_id = frame.get("id")
        if not isinstance(request_id, str):
            return
        self._log(f"cancelling interactive OMP dialog method={method!r}")
        try:
            self._send({"type": "extension_ui_response", "id": request_id, "cancelled": True})
        except OmpProcessError as exc:
            self._log(f"could not answer OMP dialog: {exc}")

    def _clear_active_prompt(self, events: queue.Queue[dict[str, Any] | BaseException]) -> None:
        with self._state_lock:
            if self._active_events is events:
                self._active_events = None
                self._active_prompt_id = None

    def _mark_closed(self, error: OmpProcessError) -> None:
        with self._state_lock:
            if self._closed_error is not None:
                return
            self._closed_error = error
            active = self._active_events
            self._active_events = None
            self._active_prompt_id = None
        self._ready_event.set()
        with self._settle_condition:
            self._needs_settle = False
            self._settle_condition.notify_all()
        if active is not None:
            try:
                active.put_nowait(error)
            except queue.Full:
                pass
        with self._response_lock:
            pending = list(self._pending_responses.values())
            self._pending_responses.clear()
        for response_queue in pending:
            try:
                response_queue.put_nowait(error)
            except queue.Full:
                pass

    def is_alive(self) -> bool:
        """Return whether the OMP RPC process is still running."""
        proc = self._proc
        return proc is not None and proc.poll() is None and self._closed_error is None

    def prompt(self, prompt: str, on_wait: Callable[[], None] | None = None) -> str:
        """Run one prompt and return the final assistant message's text."""
        if not self.is_alive():
            raise OmpProcessError("OMP RPC process is not running")
        self._wait_until_settled(on_wait)
        events: queue.Queue[dict[str, Any] | BaseException] = queue.Queue()
        prompt_id = self._next_id("prompt")
        with self._state_lock:
            if self._active_events is not None:
                raise OmpProcessError("another OMP prompt is already active")
            self._active_events = events
            self._active_prompt_id = prompt_id
        try:
            try:
                response = self._request("prompt", request_id=prompt_id, message=prompt)
            except OmpProcessError:
                self._terminate()
                raise
            if not response.get("success"):
                raise OmpPromptError(str(response.get("error") or "OMP rejected the prompt"))
            data = response.get("data")
            if isinstance(data, dict) and data.get("agentInvoked") is False:
                return ""
            return self._collect_prompt(events, prompt_id, on_wait)
        finally:
            self._clear_active_prompt(events)

    def _collect_prompt(
        self,
        events: queue.Queue[dict[str, Any] | BaseException],
        prompt_id: str,
        on_wait: Callable[[], None] | None,
    ) -> str:
        last_text: str | None = None
        next_beat = time.monotonic() + self._heartbeat_interval_s
        while True:
            timeout = None if on_wait is None else max(0.0, next_beat - time.monotonic())
            try:
                frame = events.get(timeout=timeout)
            except queue.Empty:
                self._wait_callback(on_wait, events, prompt_id)
                next_beat = time.monotonic() + self._heartbeat_interval_s
                continue
            if on_wait is not None and time.monotonic() >= next_beat:
                self._wait_callback(on_wait, events, prompt_id)
                next_beat = time.monotonic() + self._heartbeat_interval_s
            if isinstance(frame, BaseException):
                raise frame
            frame_type = frame.get("type")
            if frame_type == "message_end":
                message = frame.get("message")
                if isinstance(message, dict) and message.get("role") == "assistant":
                    last_text = extract_assistant_text(message)
            elif frame_type == "prompt_result":
                status = frame.get("status")
                if status == "completed":
                    return last_text or ""
                if status == "aborted":
                    raise OmpAborted("OMP aborted the prompt")
                error = frame.get("error")
                error_message = error.get("message") if isinstance(error, dict) else None
                raise OmpPromptError(error_message or f"OMP prompt failed with status {status!r}")

    def _wait_callback(
        self,
        on_wait: Callable[[], None] | None,
        events: queue.Queue[dict[str, Any] | BaseException],
        prompt_id: str,
    ) -> None:
        if on_wait is None:
            return
        try:
            on_wait()
        except BaseException:
            self._abort_prompt(events, prompt_id)
            raise

    def _abort_prompt(
        self,
        events: queue.Queue[dict[str, Any] | BaseException],
        prompt_id: str,
    ) -> None:
        self._log("client disconnected; aborting active OMP prompt")
        try:
            self._send({"type": "abort", "id": self._next_id("abort")})
        except OmpProcessError:
            self._terminate()
            return
        deadline = time.monotonic() + self._abort_timeout_s
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                self._log("OMP did not acknowledge abort; terminating process")
                self._terminate()
                return
            try:
                frame = events.get(timeout=remaining)
            except queue.Empty:
                self._log("OMP did not acknowledge abort; terminating process")
                self._terminate()
                return
            if isinstance(frame, BaseException):
                return
            if frame.get("type") == "prompt_result" and frame.get("id") == prompt_id:
                return

    def _wait_until_settled(self, on_wait: Callable[[], None] | None) -> None:
        while True:
            with self._settle_condition:
                if self._closed_error is not None:
                    raise self._closed_error
                if not self._needs_settle:
                    return
                self._settle_condition.wait(
                    timeout=None if on_wait is None else self._heartbeat_interval_s
                )
                if self._closed_error is not None:
                    raise self._closed_error
                if not self._needs_settle:
                    return
            if on_wait is not None:
                on_wait()

    def _terminate(self) -> None:
        proc = self._proc
        if proc is None or proc.poll() is not None:
            return
        try:
            proc.terminate()
            proc.wait(timeout=2)
        except subprocess.TimeoutExpired:
            proc.kill()
            try:
                proc.wait(timeout=2)
            except subprocess.TimeoutExpired:
                pass
        except OSError:
            pass

    def close(self) -> None:
        """Close OMP stdin, wait for a graceful exit, and stop it if needed."""
        proc = self._proc
        if proc is None:
            return
        try:
            if proc.stdin is not None:
                proc.stdin.close()
        except OSError:
            pass
        try:
            proc.wait(timeout=self._abort_timeout_s)
        except subprocess.TimeoutExpired:
            self._terminate()
        self._mark_closed(OmpProcessError("OMP RPC process closed"))
        for thread in self._threads:
            if thread is not threading.current_thread():
                thread.join(timeout=1)
        for stream in (proc.stdin, proc.stdout, proc.stderr):
            if stream is not None:
                try:
                    stream.close()
                except OSError:
                    pass
