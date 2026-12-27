from __future__ import annotations

import json
import os
from pathlib import Path

# Voice conversations are tracked alongside the Open WebUI chat identity, not the
# OMP session: voice turns are separate from OMP task history and must survive
# across calls for the same chat.
MAX_TURNS = 10


def _path() -> Path:
    base = os.getenv("LIVEKIT_VOICE_MEMORY_DIR", str(Path.home() / ".local/state/livekit-omp"))
    return Path(base) / "voice-memory.json"


def load(chat_id: str) -> list[tuple[str, str]]:
    """Return the stored (role, text) turns for a chat, oldest first."""
    path = _path()
    if not path.exists():
        return []
    try:
        data = json.loads(path.read_text())
    except (json.JSONDecodeError, OSError):
        return []
    turns = data.get(chat_id, [])
    return [(str(role), str(text)) for role, text in turns][-MAX_TURNS:]


def save(chat_id: str, turns: list[tuple[str, str]]) -> None:
    """Persist the last MAX_TURNS (role, text) turns for a chat."""
    path = _path()
    path.parent.mkdir(parents=True, exist_ok=True)
    data: dict[str, list[list[str]]] = {}
    if path.exists():
        try:
            data = json.loads(path.read_text())
        except (json.JSONDecodeError, OSError):
            data = {}
    data[chat_id] = [[role, text] for role, text in turns][-MAX_TURNS:]
    tmp = path.with_suffix(".tmp")
    tmp.write_text(json.dumps(data))
    tmp.replace(path)
