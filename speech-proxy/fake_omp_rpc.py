#!/usr/bin/env python3
"""Fake `omp --mode rpc` peer used only by the speech-proxy tests."""

from __future__ import annotations

import base64
import json
import os
import select
import sys
import time
from typing import Any

READY = {
    "type": "ready",
    "protocolVersion": 1,
    "supportedProtocolVersions": [1, 2],
    "maxFrameBytes": 1048576,
    "maxReassembledFrameBytes": 67108864,
}
CHUNK_SIZE = 48


class FakeOmp:
    def __init__(self) -> None:
        self.chunk_events = os.environ.get("FAKE_OMP_CHUNK") == "1"
        self.slow_seconds = float(os.environ.get("FAKE_OMP_SLOW_SECONDS", "2.0"))
        self.noisy_seconds = float(os.environ.get("FAKE_OMP_NOISY_SECONDS", "0.30"))
        self.chunk_number = 0

    def emit(self, frame: dict[str, Any]) -> None:
        if self.chunk_events and frame.get("type") in {"message_end", "prompt_result", "tool_execution_end"}:
            self.emit_chunked(frame)
            return
        sys.stdout.write(json.dumps(frame, separators=(",", ":")) + "\n")
        sys.stdout.flush()

    def emit_chunked(self, frame: dict[str, Any]) -> None:
        self.chunk_number += 1
        chunk_id = f"chunk-{self.chunk_number}"
        payload = json.dumps(frame, separators=(",", ":")).encode("utf-8")
        pieces = [payload[i : i + CHUNK_SIZE] for i in range(0, len(payload), CHUNK_SIZE)]
        for index, piece in enumerate(pieces):
            line = {
                "type": "rpc_chunk",
                "chunkId": chunk_id,
                "index": index,
                "count": len(pieces),
                "byteLength": len(payload),
                "data": base64.b64encode(piece).decode("ascii"),
            }
            sys.stdout.write(json.dumps(line, separators=(",", ":")) + "\n")
        sys.stdout.flush()

    def response(self, request_id: Any, command: str, *, success: bool = True, data: Any = None, error: str | None = None) -> None:
        frame: dict[str, Any] = {"id": request_id, "type": "response", "command": command, "success": success}
        if data is not None:
            frame["data"] = data
        if error is not None:
            frame["error"] = error
        self.emit(frame)

    def read_frame(self, timeout: float | None) -> dict[str, Any] | None:
        pending = select.select([sys.stdin], [], [], timeout) if timeout is not None else select.select([sys.stdin], [], [])[0]
        if not pending[0]:
            return None
        line = sys.stdin.readline()
        if not line:
            raise SystemExit(0)
        return json.loads(line)

    def prompt_result(self, request_id: str, status: str = "completed", *, session_settled: bool = True, error: str | None = None) -> None:
        frame: dict[str, Any] = {
            "type": "prompt_result",
            "id": request_id,
            "status": status,
            "agentInvoked": True,
            "sessionSettled": session_settled,
        }
        if error is not None:
            frame["error"] = {"message": error}
        self.emit(frame)

    def assistant_message(self, content: list[dict[str, Any]], stop_reason: str = "stop") -> None:
        self.emit(
            {
                "type": "message_end",
                "messageId": "msg-assistant",
                "message": {"role": "assistant", "content": content, "stopReason": stop_reason},
            }
        )

    def run_prompt(self, request_id: str, message: str) -> None:
        self.response(request_id, "prompt", data={"agentInvoked": True})
        self.emit({"type": "agent_start"})
        if message == "slow":
            self.run_slow_prompt(request_id)
            return
        if message == "noisy":
            self.run_noisy_prompt(request_id)
            return
        if message == "crash":
            raise SystemExit(3)
        if message == "error":
            self.prompt_result(request_id, "error", error="provider exploded")
            return
        if message == "confirm":
            self.emit({"type": "extension_ui_request", "id": "ui-1", "method": "confirm", "title": "Confirm", "message": "Proceed?"})
            reply = self.read_frame(timeout=2.0)
            if reply is None or reply.get("type") != "extension_ui_response" or reply.get("cancelled") is not True:
                self.prompt_result(request_id, "error", error="dialog was not cancelled")
                return
            self.assistant_message([{"type": "text", "text": "Dialog cancelled."}])
            self.finish_turn(request_id)
            return
        if message == "only-tool":
            self.emit(
                {
                    "type": "tool_execution_end",
                    "toolCallId": "call-1",
                    "toolName": "bash",
                    "result": {"content": [{"type": "text", "text": "SECRET_TOOL_OUTPUT"}]},
                    "isError": False,
                }
            )
            self.assistant_message(
                [
                    {"type": "thinking", "thinking": "SECRET_THINKING"},
                    {"type": "toolCall", "id": "call-1", "name": "bash", "arguments": {"command": "echo SECRET_TOOL_OUTPUT"}},
                ],
                stop_reason="toolUse",
            )
            self.finish_turn(request_id)
            return
        self.emit(
            {
                "type": "tool_execution_end",
                "toolCallId": "call-1",
                "toolName": "bash",
                "result": {"content": [{"type": "text", "text": "SECRET_TOOL_OUTPUT"}]},
                "isError": False,
            }
        )
        self.emit(
            {
                "type": "message_end",
                "messageId": "msg-tool-result",
                "message": {"role": "toolResult", "content": [{"type": "text", "text": "SECRET_TOOL_OUTPUT"}]},
            }
        )
        self.assistant_message(
            [
                {"type": "thinking", "thinking": "SECRET_THINKING"},
                {"type": "text", "text": "Let me check."},
                {"type": "toolCall", "id": "call-1", "name": "bash", "arguments": {"command": "echo SECRET_TOOL_OUTPUT"}},
            ],
            stop_reason="toolUse",
        )
        self.emit(
            {
                "type": "message_update",
                "messageId": "msg-final",
                "assistantMessageEvent": {"type": "text_delta", "delta": "SECRET_STREAM_DELTA"},
                "message": {"role": "assistant", "content": []},
            }
        )
        self.assistant_message(
            [
                {"type": "thinking", "thinking": "SECRET_FINAL_THINKING"},
                {"type": "text", "text": "Final spoken answer."},
            ]
        )
        self.finish_turn(request_id)

    def run_slow_prompt(self, request_id: str) -> None:
        deadline = time.monotonic() + self.slow_seconds
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                self.assistant_message([{"type": "text", "text": "Slow done."}])
                self.finish_turn(request_id)
                return
            frame = self.read_frame(timeout=min(0.05, remaining))
            if frame is None:
                continue
            if frame.get("type") == "abort":
                self.response(frame.get("id"), "abort", data={})
                self.prompt_result(request_id, "aborted")
                return
            if frame.get("type") == "prompt":
                self.response(frame.get("id"), "prompt", success=False, error="busy")
                return

    def run_noisy_prompt(self, request_id: str) -> None:
        deadline = time.monotonic() + self.noisy_seconds
        while time.monotonic() < deadline:
            frame = self.read_frame(timeout=0)
            if frame is not None:
                if frame.get("type") == "abort":
                    self.response(frame.get("id"), "abort", data={})
                    self.prompt_result(request_id, "aborted")
                    return
                if frame.get("type") == "prompt":
                    self.response(frame.get("id"), "prompt", success=False, error="busy")
                    return
            self.emit(
                {
                    "type": "message_update",
                    "messageId": "msg-noisy",
                    "assistantMessageEvent": {"type": "thinking_delta", "delta": "thinking"},
                    "message": {"role": "assistant", "content": []},
                }
            )
            time.sleep(0.005)
        self.assistant_message([{"type": "text", "text": "Noisy done."}])
        self.finish_turn(request_id)

    def finish_turn(self, request_id: str) -> None:
        self.emit({"type": "agent_end", "messages": [], "isTerminal": True, "yielded": True})
        self.prompt_result(request_id)


def main() -> int:
    fake = FakeOmp()
    fake.emit(READY)
    for raw in sys.stdin:
        line = raw.strip()
        if not line:
            continue
        try:
            frame = json.loads(line)
        except json.JSONDecodeError:
            continue
        kind = frame.get("type")
        request_id = frame.get("id")
        if kind == "negotiate_protocol":
            fake.response(request_id, "negotiate_protocol", data={})
        elif kind == "prompt":
            fake.run_prompt(str(request_id), str(frame.get("message", "")))
        elif kind == "abort":
            fake.response(request_id, "abort", data={})
        elif kind == "extension_ui_response":
            continue
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
