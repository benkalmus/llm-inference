from __future__ import annotations

import asyncio
import logging
from typing import Any
from urllib.parse import quote, urlencode

import aiohttp

logger = logging.getLogger("livekit-omp.worker")


class WorkerError(RuntimeError):
    pass


class WorkerClient:
    """Async client for the local Go OMP worker task API."""

    def __init__(
        self,
        base_url: str,
        *,
        poll_interval: float = 0.25,
        request_timeout: float = 30.0,
    ) -> None:
        self._base_url = base_url.rstrip("/")
        self._poll_interval = poll_interval
        self._request_timeout = request_timeout
        self._session: aiohttp.ClientSession | None = None

    def _get_session(self) -> aiohttp.ClientSession:
        if self._session is None or self._session.closed:
            timeout = aiohttp.ClientTimeout(total=self._request_timeout)
            self._session = aiohttp.ClientSession(timeout=timeout)
        return self._session

    async def close(self) -> None:
        if self._session is not None and not self._session.closed:
            await self._session.close()
        self._session = None

    async def _request_json(
        self,
        method: str,
        path: str,
        payload: dict[str, Any] | None = None,
    ) -> tuple[int, Any]:
        session = self._get_session()
        try:
            async with session.request(method, f"{self._base_url}{path}", json=payload) as response:
                text = await response.text()
                try:
                    body = await response.json(content_type=None)
                except Exception:
                    body = text
                return response.status, body
        except (aiohttp.ClientError, TimeoutError) as exc:
            # A worker blip must not crash the voice job: callers guard on
            # WorkerError, so surface connection failures through it.
            raise WorkerError(f"worker unreachable: {exc}") from exc

    async def create_task(self, chat_id: str, prompt: str) -> str:
        status, body = await self._request_json(
            "POST", "/v1/tasks", {"chat_id": chat_id, "prompt": prompt}
        )
        if status != 202:
            raise WorkerError(f"create task failed ({status}): {body}")
        task_id = body.get("task_id") if isinstance(body, dict) else None
        if not isinstance(task_id, str) or not task_id:
            raise WorkerError(f"create task response missing task_id: {body}")
        return task_id

    async def get_task(self, task_id: str) -> dict[str, Any]:
        status, body = await self._request_json("GET", f"/v1/tasks/{task_id}")
        if status != 200 or not isinstance(body, dict):
            raise WorkerError(f"get task failed ({status}): {body}")
        return body

    async def latest_task(self, chat_id: str) -> dict[str, Any]:
        status, body = await self._request_json(
            "GET", f"/v1/tasks?chat_id={quote(chat_id)}"
        )
        if status == 404:
            return {}
        if status != 200 or not isinstance(body, dict):
            raise WorkerError(f"latest task failed ({status}): {body}")
        return body

    async def cancel_task(self, task_id: str) -> dict[str, Any]:
        status, body = await self._request_json("POST", f"/v1/tasks/{task_id}/cancel")
        if status not in (200, 202):
            raise WorkerError(f"cancel task failed ({status}): {body}")
        return body if isinstance(body, dict) else {}

    async def steer_task(self, task_id: str, message: str) -> bool:
        status, body = await self._request_json(
            "POST", f"/v1/tasks/{task_id}/steer", {"message": message}
        )
        if status not in (200, 202):
            raise WorkerError(f"steer task failed ({status}): {body}")
        return bool(isinstance(body, dict) and body.get("accepted"))

    async def wait_task(self, task_id: str) -> str:
        terminal_states = {"completed", "failed", "cancelled"}
        while True:
            task = await self.get_task(task_id)
            state = task.get("state")
            if state in terminal_states:
                if state == "completed":
                    result = task.get("result", "")
                    return result if isinstance(result, str) else str(result)
                error = task.get("error") or state
                raise WorkerError(f"task {state}: {error}")
            await asyncio.sleep(self._poll_interval)

    async def run_task(self, chat_id: str, prompt: str) -> str:
        task_id = await self.create_task(chat_id, prompt)
        try:
            return await self.wait_task(task_id)
        except asyncio.CancelledError:
            cancel = asyncio.create_task(self.cancel_task(task_id))
            await asyncio.shield(cancel)
            raise
    async def voice_turns(self, chat_id: str, limit: int = 10) -> list[dict[str, str]]:
        """Return the most recent spoken turns for a chat, oldest first."""
        status, body = await self._request_json(
            "GET", f"/v1/voice/turns?chat_id={chat_id}&limit={limit}"
        )
        if status != 200 or not isinstance(body, dict):
            raise WorkerError(f"voice turns failed ({status}): {body}")
        turns = body.get("turns")
        return turns if isinstance(turns, list) else []

    async def clear_voice_turns(self, chat_id: str) -> None:
        """Delete all spoken turns for a chat."""
        status, body = await self._request_json(
            "DELETE", f"/v1/voice/turns?chat_id={chat_id}"
        )
        if status != 200:
            raise WorkerError(f"clear voice turns failed ({status}): {body}")

    async def sessions(self) -> dict[str, str]:
        """Return the chat-to-OMP-session mapping known to the worker."""
        status, body = await self._request_json("GET", "/v1/sessions")
        if status != 200 or not isinstance(body, dict):
            raise WorkerError(f"sessions failed ({status}): {body}")
        mapping = body.get("sessions")
        return mapping if isinstance(mapping, dict) else {}

    async def new_session(self, chat_id: str) -> str:
        """Mint a fresh OMP session for a chat and return its new session id."""
        status, body = await self._request_json(
            "POST", "/v1/sessions/new", {"chat_id": chat_id}
        )
        if status != 200 or not isinstance(body, dict):
            raise WorkerError(f"new session failed ({status}): {body}")
        return str(body.get("session_id", ""))

    async def switch_session(self, chat_id: str, session_id: str) -> bool:
        """Point a chat at another saved OMP session. Returns whether it applied."""
        status, body = await self._request_json(
            "POST", "/v1/sessions/switch", {"chat_id": chat_id, "session_id": session_id}
        )
        return status == 200 and isinstance(body, dict)

    async def swap_session(self, chat_id_a: str, chat_id_b: str) -> bool:
        """Exchange the session mappings of two chats. Returns whether it applied."""
        status, body = await self._request_json(
            "POST", "/v1/sessions/swap", {"chat_id_a": chat_id_a, "chat_id_b": chat_id_b}
        )
        return status == 200 and isinstance(body, dict)

    async def search_voice(self, query: str, chat_id: str = "", limit: int = 10) -> list[dict[str, Any]]:
        """Search spoken turns across chats (or one chat) for a query."""
        params = {"q": query, "limit": limit}
        if chat_id:
            params["chat_id"] = chat_id
        status, body = await self._request_json("GET", f"/v1/voice/search?{urlencode(params)}")
        if status != 200 or not isinstance(body, dict):
            raise WorkerError(f"voice search failed ({status}): {body}")
        turns = body.get("turns")
        return turns if isinstance(turns, list) else []

    async def append_voice_turn(self, chat_id: str, role: str, text: str) -> None:
        """Persist one spoken turn for a chat. Best-effort: never raises."""
        try:
            status, body = await self._request_json(
                "POST", "/v1/voice/turns", {"chat_id": chat_id, "role": role, "text": text}
            )
            if status not in (200, 202):
                logger.warning("append voice turn failed (%s): %s", status, body)
        except Exception as exc:
            logger.warning("append voice turn error: %s", exc)

    async def answer_dialog(self, request_id: str, value: str, cancelled: bool = False) -> bool:
        """Answer a pending OMP dialog. Returns whether the id was still pending."""
        status, body = await self._request_json(
            "POST", f"/v1/dialogs/{request_id}", {"cancelled": cancelled, "value": value}
        )
        return status == 200
