from __future__ import annotations

import os
from dataclasses import dataclass
from pathlib import Path


@dataclass(frozen=True)
class Settings:
    livekit_url: str
    livekit_api_key: str
    livekit_api_secret: str
    worker_url: str
    llm_base_url: str
    llm_api_key: str
    llm_model: str
    stt_base_url: str
    stt_api_key: str
    stt_model: str
    tts_base_url: str
    tts_api_key: str
    tts_model: str
    tts_voice: str
    tts_response_format: str = "wav"
    tts_sample_rate: int = 24000
    worker_poll_interval: float = 0.25
    max_chat_items: int = 60
    voice_state_path: str = ""

    @classmethod
    def from_env(cls) -> "Settings":
        voice_state_path = _voice_state_path()
        # A voice chosen on the fly persists and overrides the env default.
        tts_voice = os.getenv("OMP_VOICE_TTS_VOICE", "ryan")
        if voice_state_path:
            try:
                stored = Path(voice_state_path).read_text(encoding="utf-8").strip()
            except OSError:
                stored = ""
            if stored:
                tts_voice = stored
        return cls(
            livekit_url=os.getenv("LIVEKIT_URL", "ws://127.0.0.1:7880"),
            livekit_api_key=os.getenv("LIVEKIT_API_KEY", "devkey"),
            livekit_api_secret=os.getenv("LIVEKIT_API_SECRET", "secret"),
            worker_url=os.getenv("OMP_WORKER_URL", "http://127.0.0.1:8770"),
            llm_base_url=os.getenv("OMP_VOICE_LLM_BASE_URL", "https://openrouter.ai/api/v1"),
            llm_api_key=os.getenv("OPENROUTER_API_KEY", ""),
            llm_model=os.getenv("OMP_VOICE_LLM_MODEL", "deepseek/deepseek-v4.1-flash-1017"),
            stt_base_url=os.getenv("OMP_VOICE_STT_BASE_URL", "http://127.0.0.1:9900/v1"),
            stt_api_key=os.getenv("OMP_VOICE_STT_API_KEY", "local"),
            stt_model=os.getenv("OMP_VOICE_STT_MODEL", "cohere-transcribe-2.0"),
            tts_base_url=os.getenv("OMP_VOICE_TTS_BASE_URL", "http://127.0.0.1:8003/v1"),
            tts_api_key=os.getenv("OMP_VOICE_TTS_API_KEY", "local"),
            tts_model=os.getenv(
                "OMP_VOICE_TTS_MODEL", "Qwen3-TTS-12Hz-1.7B-CustomVoice"
            ),
            tts_voice=tts_voice,
            tts_response_format=os.getenv("OMP_VOICE_TTS_RESPONSE_FORMAT", "wav"),
            tts_sample_rate=int(os.getenv("OMP_VOICE_TTS_SAMPLE_RATE", "24000")),
            worker_poll_interval=float(os.getenv("OMP_WORKER_POLL_INTERVAL", "0.25")),
            max_chat_items=int(os.getenv("OMP_VOICE_MAX_CHAT_ITEMS", "60")),
            voice_state_path=voice_state_path,
        )


def _voice_state_path() -> str:
    """Return the path holding the last spoken voice chosen on the fly."""
    override = os.getenv("OMP_VOICE_STATE_PATH", "").strip()
    if override:
        return override
    home = os.getenv("HOME", "").strip()
    if not home:
        return ""
    return str(Path(home) / ".local" / "state" / "livekit-omp" / "voice")
