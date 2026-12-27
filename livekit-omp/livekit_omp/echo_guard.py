"""Lexical echo guard for the LiveKit voice agent.

Ports the full/mixed/remainder classification from
speech-omp-proxy/internal/realtime/echo.go so speaker echo captured by the
microphone is filtered at the final-STT-transcript boundary, before it reaches
the overlap router, the bridge transcript emit, or the voice store.
"""

from __future__ import annotations


def normalize_phrase(text: str) -> str:
    """Lowercase and replace every non-alphanumeric rune with a space."""
    out = []
    for char in text.lower():
        out.append(char if char.isalnum() else " ")
    return "".join(out)


def _required_echo_run(assistant_words: int) -> int:
    min_run = min(2, assistant_words)
    return max((assistant_words * 4 + 4) // 5, min_run)


def _required_transcript_run(transcript_words: int) -> int:
    return max((transcript_words * 3 + 4) // 5, 2)


def _longest_common_run(first: list[str], second: list[str]) -> tuple[int, int]:
    best_length = 0
    best_start = 0
    previous = [0] * (len(second) + 1)
    for i in range(1, len(first) + 1):
        current = [0] * (len(second) + 1)
        for j in range(1, len(second) + 1):
            if first[i - 1] != second[j - 1]:
                continue
            current[j] = previous[j - 1] + 1
            if current[j] > best_length:
                best_length = current[j]
                best_start = i - best_length
        previous = current
    return best_length, best_start


def _remaining_words(words: list[str], start: int, length: int) -> list[str]:
    return words[:start] + words[start + length :]


def _word_overlap(transcript_words: list[str], assistant_words: list[str]) -> float:
    assistant_set = set(assistant_words)
    matched = sum(1 for word in transcript_words if word in assistant_set)
    return matched / len(transcript_words)


def _analyze_mixed_echo(
    transcript_words: list[str], assistant_words: list[str], is_interrupt
) -> str:
    run_length, run_start = _longest_common_run(transcript_words, assistant_words)
    extra_words = len(transcript_words) - run_length
    if extra_words < 1 or (
        run_length < _required_echo_run(len(assistant_words))
        and run_length < _required_transcript_run(len(transcript_words))
    ):
        return ""
    remainder_words = _remaining_words(transcript_words, run_start, run_length)
    remainder = " ".join(remainder_words)
    if len(remainder_words) >= 2 or is_interrupt(remainder):
        return remainder
    return ""


def analyze_echo(transcript: str, assistant: str, is_interrupt) -> tuple[str, str]:
    """Classify a transcript against the assistant speech that was audible.

    Returns ("echo", "") for a full echo, ("mixed", remainder) when the
    transcript carries an echo run plus real user words, and ("clean", "")
    otherwise. ``is_interrupt`` reports whether a remainder is a stop phrase.
    """
    transcript_phrase = normalize_phrase(transcript)
    assistant_phrase = normalize_phrase(assistant)
    if not transcript_phrase or not assistant_phrase:
        return ("clean", "")
    if f" {transcript_phrase} " in f" {assistant_phrase} ":
        return ("echo", "")
    transcript_words = transcript_phrase.split()
    assistant_words = assistant_phrase.split()
    remainder = _analyze_mixed_echo(transcript_words, assistant_words, is_interrupt)
    if remainder:
        return ("mixed", remainder)
    if len(transcript_words) >= 2 and _word_overlap(transcript_words, assistant_words) >= 0.65:
        return ("echo", "")
    return ("clean", "")


class EchoGuard:
    """Tracks the assistant's recent speech and classifies incoming transcripts."""

    def __init__(self, is_interrupt) -> None:
        self._reference = ""
        self._is_interrupt = is_interrupt

    def set_reference(self, text: str) -> None:
        self._reference = normalize_phrase(text)

    def classify(self, text: str) -> tuple[str, str]:
        return analyze_echo(text, self._reference, self._is_interrupt)
