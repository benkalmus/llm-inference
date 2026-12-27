"""Context-driven TTS delivery for the Qwen3-TTS backend.

The OpenAI-compatible TTS plugin sends a single static ``instructions`` string for
every utterance, so Qwen3-TTS drifts between calm, frantic, chaotic, and whisper.
``ContextTTS`` classifies each assistant utterance and sets a matching delivery
instruction before the plugin snapshots its options, making prosody intentional and
context-driven instead of random.
"""

from __future__ import annotations

import re

from livekit.agents.types import DEFAULT_API_CONNECT_OPTIONS
from livekit.agents.types import APIConnectOptions
from livekit.plugins import openai

# The Qwen3-TTS CustomVoice voices the backend accepts. The tts proxy falls back
# to the default voice for anything outside this set, so the agent validates here.
QWEN_VOICES = (
    "aiden",
    "dylan",
    "eric",
    "ono_anna",
    "ryan",
    "serena",
    "sohee",
    "uncle_fu",
    "vivian",
)

# Qwen3-TTS CustomVoice follows the ``instructions`` field as a style directive.
DELIVERY_INSTRUCTIONS = {
    "neutral": "Speak clearly and naturally at a steady, warm conversational pace.",
    "urgent": "Speak with urgent, alert emphasis, a little faster, stressing the important words.",
    "lively": "Speak brightly and energetically with a lively, upbeat tone.",
    "soft": "Speak softly and gently in a calm, reassuring tone, a little slower.",
    "serious": "Speak in a serious, measured, deliberate tone with clear emphasis.",
}

# Cue words per delivery mode. Single-word cues match on word boundaries; phrases
# with a space match as substrings. Distinct matched cues are counted, not
# occurrences, so one repeated word cannot dominate.
CUES: dict[str, tuple[str, ...]] = {
    "urgent": (
        "warning",
        "careful",
        "caution",
        "urgent",
        "danger",
        "alert",
        "must",
        "never",
        "immediately",
        "critical",
        "error",
        "failed",
        "fails",
        "broken",
        "wrong",
        "missing",
        "expired",
        "denied",
        "blocked",
        "lost",
    ),
    "lively": (
        "great",
        "excellent",
        "awesome",
        "perfect",
        "wonderful",
        "successfully",
        "success",
        "done",
        "finished",
        "complete",
        "completed",
        "nice",
        "cool",
        "amazing",
        "love",
        "congrats",
        "congratulations",
        "well done",
        "beautiful",
        "great news",
    ),
    "soft": (
        "sorry",
        "calm",
        "relax",
        "reassuring",
        "gently",
        "quietly",
        "no problem",
        "don't worry",
        "do not worry",
        "it's okay",
        "its okay",
        "take your time",
        "comfort",
    ),
    "serious": (
        "serious",
        "important",
        "note that",
        "remember",
        "however",
        "therefore",
        "consequently",
        "analysis",
        "conclusion",
        "definition",
        "precisely",
        "exactly",
    ),
}

# Tie-break order when two modes match the same number of cues.
_PRIORITY = ("urgent", "serious", "lively", "soft")


def _matches(text: str, cue: str) -> bool:
    if " " in cue:
        return cue in text
    return re.search(rf"\b{re.escape(cue)}\b", text) is not None


def choose_delivery(text: str) -> str:
    """Return the delivery mode that best fits the utterance, or neutral."""
    lowered = text.lower()
    scores: dict[str, int] = {}
    for mode, cues in CUES.items():
        score = sum(1 for cue in cues if _matches(lowered, cue))
        if score:
            scores[mode] = score
    if not scores:
        return "neutral"
    return max(scores, key=lambda mode: (scores[mode], -_PRIORITY.index(mode)))


class ContextTTS(openai.TTS):
    """OpenAI-compatible TTS that picks a delivery instruction per utterance."""

    def synthesize(
        self, text: str, *, conn_options: APIConnectOptions = DEFAULT_API_CONNECT_OPTIONS
    ) -> openai.tts.ChunkedStream:
        self._opts.instructions = DELIVERY_INSTRUCTIONS[choose_delivery(text)]
        return super().synthesize(text, conn_options=conn_options)