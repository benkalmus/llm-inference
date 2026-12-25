import os
import sys
import time
import unittest
from pathlib import Path

from omp_rpc import (
    OmpProcessError,
    OmpPromptError,
    OmpRpcProcess,
    extract_assistant_text,
)

FIXTURE = Path(__file__).with_name("fake_omp_rpc.py")


class PromptDisconnected(RuntimeError):
    pass


def fixture_command() -> list[str]:
    return [sys.executable, "-u", str(FIXTURE)]


class ExtractAssistantTextTests(unittest.TestCase):
    def test_keeps_only_text_blocks(self) -> None:
        message = {
            "role": "assistant",
            "content": [
                {"type": "thinking", "thinking": "hidden"},
                {"type": "text", "text": "Visible "},
                {"type": "toolCall", "name": "bash", "arguments": {}},
                {"type": "text", "text": "answer."},
                {"type": "image", "data": "abc"},
            ],
        }

        self.assertEqual(extract_assistant_text(message), "Visible answer.")

    def test_returns_none_without_text_or_for_other_roles(self) -> None:
        self.assertIsNone(
            extract_assistant_text(
                {"role": "assistant", "content": [{"type": "toolCall", "name": "bash"}]}
            )
        )
        self.assertIsNone(extract_assistant_text({"role": "toolResult", "content": "secret"}))


class OmpRpcProcessTests(unittest.TestCase):
    def start_process(self, env=None) -> OmpRpcProcess:
        process = OmpRpcProcess(
            fixture_command(),
            heartbeat_interval_s=0.05,
            start_timeout_s=5.0,
            command_timeout_s=5.0,
            abort_timeout_s=2.0,
            env=env,
        )
        process.start()
        self.addCleanup(process.close)
        return process

    def test_prompt_returns_only_final_assistant_text(self) -> None:
        process = self.start_process()

        reply = process.prompt("hello")

        self.assertEqual(reply, "Final spoken answer.")

    def test_prompt_returns_empty_when_final_message_has_no_text(self) -> None:
        process = self.start_process()

        reply = process.prompt("only-tool")

        self.assertEqual(reply, "")

    def test_reassembles_chunked_frames(self) -> None:
        env = os.environ.copy()
        env["FAKE_OMP_CHUNK"] = "1"
        process = self.start_process(env=env)

        reply = process.prompt("hello")

        self.assertEqual(reply, "Final spoken answer.")
        self.assertTrue(process.is_alive())

    def test_cancels_interactive_ui_dialog(self) -> None:
        process = self.start_process()

        reply = process.prompt("confirm")

        self.assertEqual(reply, "Dialog cancelled.")

    def test_provider_error_raises_prompt_error_and_keeps_process_alive(self) -> None:
        process = self.start_process()

        with self.assertRaises(OmpPromptError) as raised:
            process.prompt("error")
        reply = process.prompt("hello")

        self.assertIn("provider exploded", str(raised.exception))
        self.assertEqual(reply, "Final spoken answer.")

    def test_keepalive_fires_while_omp_streams_events(self) -> None:
        env = os.environ.copy()
        env["FAKE_OMP_NOISY_SECONDS"] = "0.28"
        process = self.start_process(env=env)
        beats = 0

        def on_wait() -> None:
            nonlocal beats
            beats += 1

        reply = process.prompt("noisy", on_wait=on_wait)

        self.assertEqual(reply, "Noisy done.")
        self.assertGreaterEqual(beats, 2)

    def test_disconnect_aborts_slow_prompt(self) -> None:
        process = self.start_process()

        def on_wait() -> None:
            raise PromptDisconnected("client closed")

        started = time.monotonic()
        with self.assertRaises(PromptDisconnected):
            process.prompt("slow", on_wait=on_wait)
        elapsed = time.monotonic() - started
        reply = process.prompt("hello")

        self.assertLess(elapsed, 1.5)
        self.assertEqual(reply, "Final spoken answer.")
        self.assertTrue(process.is_alive())

    def test_process_exit_raises_process_error(self) -> None:
        process = self.start_process()

        with self.assertRaises(OmpProcessError):
            process.prompt("crash")

        self.assertFalse(process.is_alive())


if __name__ == "__main__":
    unittest.main()
