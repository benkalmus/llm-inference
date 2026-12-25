import http.client
import json
import os
import sys
import threading
import time
import unittest
from functools import partial
from pathlib import Path

from omp_proxy import (
    OmpAgent,
    OmpProxyService,
    completion_chunks,
    continuation_prompt,
    create_server,
    extract_user_messages,
    is_compaction_request,
    is_warmup_request,
    local_compaction_summary,
    parse_chat_request,
)
from omp_rpc import OmpRpcProcess

FIXTURE = Path(__file__).with_name("fake_omp_rpc.py")


def fixture_command() -> list[str]:
    return [sys.executable, "-u", str(FIXTURE)]


class StubProcess:
    def __init__(self, command, **kwargs) -> None:
        self.command = command
        self.kwargs = kwargs
        self.prompts: list[str] = []
        self.started = False
        self.closed = False

    def start(self) -> None:
        self.started = True

    def is_alive(self) -> bool:
        return self.started and not self.closed

    def prompt(self, prompt: str, on_wait=None) -> str:
        self.prompts.append(prompt)
        return f"reply:{prompt}"

    def close(self) -> None:
        self.closed = True


class StubProcessFactory:
    def __init__(self) -> None:
        self.processes: list[StubProcess] = []

    def __call__(self, command, **kwargs) -> StubProcess:
        process = StubProcess(command, **kwargs)
        self.processes.append(process)
        return process


class PureHelperTests(unittest.TestCase):
    def test_extracts_user_text_from_string_and_parts(self) -> None:
        messages = [
            {"role": "system", "content": "ignore me"},
            {"role": "user", "content": "first"},
            {
                "role": "user",
                "content": [{"type": "text", "text": "second"}, {"type": "input_audio", "data": "abc"}],
            },
            {"role": "assistant", "content": "reply"},
            {"role": "tool", "content": "tool output"},
        ]

        self.assertEqual(extract_user_messages(messages), ["first", "second"])

    def test_continuation_prompt_handles_new_retry_revision_and_restart(self) -> None:
        self.assertEqual(continuation_prompt(["one"], ["one", "two"]), "two")
        self.assertEqual(continuation_prompt(["one"], ["one"]), "one")
        self.assertEqual(continuation_prompt(["one", "two"], ["one", "revised"]), "revised")
        self.assertIsNone(continuation_prompt(["one"], ["different"]))
        self.assertIsNone(continuation_prompt(["one", "two"], ["two"]))

    def test_warmup_detection_matches_hf_probe_only(self) -> None:
        warmup = [
            {"role": "system", "content": "You are a helpful assistant"},
            {"role": "user", "content": "Hello"},
        ]

        self.assertTrue(is_warmup_request(warmup))
        self.assertFalse(
            is_warmup_request(
                [{"role": "system", "content": "Voice bridge"}, {"role": "user", "content": "Hello"}]
            )
        )

    def test_compaction_summary_ignores_tool_output(self) -> None:
        messages = [
            {"role": "system", "content": "You are a conversation memory compressor."},
            {
                "role": "user",
                "content": (
                    "Summarize the following conversation.\n"
                    "--- CONVERSATION START ---\n"
                    "User: hello there\n\n"
                    "Assistant: hi back\n\n"
                    "[Tool result: SECRET_TOOL_OUTPUT]\n\n"
                    "User: what next\n"
                    "--- CONVERSATION END ---"
                ),
            },
        ]
        self.assertTrue(is_compaction_request(messages))

        summary = json.loads(local_compaction_summary(messages[1]["content"]))

        self.assertIn("hello there", summary["user_summary"])
        self.assertIn("what next", summary["user_summary"])
        self.assertIn("hi back", summary["assistant_summary"])
        self.assertNotIn("SECRET_TOOL_OUTPUT", summary["assistant_summary"])

    def test_parse_chat_request_classifies_and_rejects(self) -> None:
        warmup = parse_chat_request(
            {
                "model": "omp",
                "messages": [
                    {"role": "system", "content": "You are a helpful assistant"},
                    {"role": "user", "content": "Hello"},
                ],
            }
        )
        chat = parse_chat_request(
            {"model": "omp", "stream": True, "messages": [{"role": "user", "content": "hello"}]}
        )

        streamed_warmup = parse_chat_request(
            {
                "model": "omp",
                "stream": True,
                "messages": [
                    {"role": "system", "content": "You are a helpful assistant"},
                    {"role": "user", "content": "Hello"},
                ],
            }
        )

        self.assertEqual(warmup.kind, "warmup")
        self.assertEqual(streamed_warmup.kind, "chat")
        self.assertEqual(chat.kind, "chat")
        self.assertEqual(chat.users, ("hello",))
        self.assertTrue(chat.stream)
        with self.assertRaises(ValueError):
            parse_chat_request({"messages": [{"role": "system", "content": "no user"}]})

    def test_completion_chunks_include_usage_only_when_requested(self) -> None:
        without_usage = completion_chunks("hi", "omp", include_usage=False)
        with_usage = completion_chunks("hi", "omp", include_usage=True)

        combined = "".join(
            chunk["choices"][0]["delta"].get("content", "") for chunk in without_usage if chunk["choices"]
        )
        self.assertEqual(combined, "hi")
        self.assertEqual(without_usage[-1]["choices"][0]["finish_reason"], "stop")
        self.assertEqual(len(with_usage), len(without_usage) + 1)
        self.assertEqual(with_usage[-1]["choices"], [])
        self.assertIn("usage", with_usage[-1])


class OmpAgentConversationTests(unittest.TestCase):
    def setUp(self) -> None:
        self.factory = StubProcessFactory()
        self.agent = OmpAgent(["omp"], process_factory=self.factory)
        self.agent.start()
        self.addCleanup(self.agent.close)

    def test_continues_session_and_restarts_for_new_conversation(self) -> None:
        self.assertEqual(self.agent.complete(["first"]), "reply:first")
        self.assertEqual(self.agent.complete(["first", "second"]), "reply:second")
        self.assertEqual(self.agent.complete(["first", "second", "second"]), "reply:second")
        self.assertEqual(self.agent.complete(["new topic"]), "reply:new topic")

        self.assertEqual(len(self.factory.processes), 2)
        first, second = self.factory.processes
        self.assertEqual(first.prompts, ["first", "second", "second"])
        self.assertTrue(first.closed)
        self.assertEqual(second.prompts, ["new topic"])

    def test_restarts_after_process_exit_and_sends_latest_message(self) -> None:
        self.agent.complete(["first"])
        self.factory.processes[0].closed = True

        reply = self.agent.complete(["first", "second"])

        self.assertEqual(reply, "reply:second")
        self.assertEqual(len(self.factory.processes), 2)
        self.assertEqual(self.factory.processes[1].prompts, ["second"])


class AdapterHTTPTests(unittest.TestCase):
    def setUp(self) -> None:
        self.agent = OmpAgent(
            fixture_command(),
            heartbeat_interval_s=0.05,
            start_timeout_s=5.0,
            command_timeout_s=5.0,
            abort_timeout_s=2.0,
        )
        self.addCleanup(self.agent.close)
        self.agent.start()
        self.service = OmpProxyService(self.agent)
        self.server = create_server("127.0.0.1", 0, self.service)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.port = self.server.server_address[1]
        self.addCleanup(self._stop_server)

    def _stop_server(self) -> None:
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=2)

    def request(self, method: str, path: str, payload=None):
        body = None if payload is None else json.dumps(payload).encode("utf-8")
        headers = {} if body is None else {"Content-Type": "application/json"}
        conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=5)
        conn.request(method, path, body=body, headers=headers)
        response = conn.getresponse()
        data = response.read()
        conn.close()
        return response.status, response.getheader("Content-Type"), data

    def test_health_and_models(self) -> None:
        status, _, body = self.request("GET", "/health")
        models_status, _, models_body = self.request("GET", "/v1/models")

        self.assertEqual(status, 200)
        self.assertEqual(json.loads(body)["omp"], "ready")
        self.assertEqual(models_status, 200)
        self.assertEqual(json.loads(models_body)["data"][0]["id"], "omp")

    def test_nonstream_chat_returns_only_final_reply(self) -> None:
        payload = {
            "model": "omp",
            "messages": [
                {"role": "system", "content": "Open WebUI voice bridge prompt"},
                {"role": "user", "content": "please check the build"},
            ],
        }

        status, _, body = self.request("POST", "/v1/chat/completions", payload)

        self.assertEqual(status, 200)
        self.assertNotIn(b"SECRET", body)
        response = json.loads(body)
        self.assertEqual(response["choices"][0]["message"]["content"], "Final spoken answer.")

    def test_stream_chat_returns_sse_without_tool_output(self) -> None:
        payload = {
            "model": "omp",
            "stream": True,
            "stream_options": {"include_usage": True},
            "messages": [{"role": "user", "content": "please check the build"}],
        }

        status, content_type, body = self.request("POST", "/v1/chat/completions", payload)

        self.assertEqual(status, 200)
        self.assertEqual(content_type, "text/event-stream")
        self.assertNotIn(b"SECRET", body)
        lines = body.decode("utf-8").splitlines()
        data_lines = [line[6:] for line in lines if line.startswith("data: ")]
        self.assertEqual(data_lines[-1], "[DONE]")
        chunks = [json.loads(line) for line in data_lines[:-1]]
        content = "".join(
            chunk["choices"][0]["delta"].get("content", "") for chunk in chunks if chunk["choices"]
        )
        self.assertEqual(content, "Final spoken answer.")
        self.assertEqual(chunks[-1]["choices"], [])
        self.assertIn("usage", chunks[-1])
        self.assertIn("finish_reason", chunks[-2]["choices"][0])

    def test_warmup_answers_without_contacting_omp(self) -> None:
        payload = {
            "model": "omp",
            "messages": [
                {"role": "system", "content": "You are a helpful assistant"},
                {"role": "user", "content": "Hello"},
            ],
        }

        status, _, body = self.request("POST", "/v1/chat/completions", payload)

        self.assertEqual(status, 200)
        self.assertEqual(json.loads(body)["choices"][0]["message"]["content"], "Hello!")

    def test_compaction_returns_json_memory_without_tool_output(self) -> None:
        payload = {
            "model": "omp",
            "messages": [
                {"role": "system", "content": "You are a conversation memory compressor."},
                {
                    "role": "user",
                    "content": (
                        "Summarize the following conversation.\n"
                        "--- CONVERSATION START ---\n"
                        "User: remember this\n\n"
                        "Assistant: remembered\n\n"
                        "Tool result: SECRET_TOOL_OUTPUT\n"
                        "--- CONVERSATION END ---"
                    ),
                },
            ],
        }

        status, _, body = self.request("POST", "/v1/chat/completions", payload)

        self.assertEqual(status, 200)
        content = json.loads(body)["choices"][0]["message"]["content"]
        summary = json.loads(content)
        self.assertIn("remember this", summary["user_summary"])
        self.assertIn("remembered", summary["assistant_summary"])
        self.assertNotIn("SECRET_TOOL_OUTPUT", summary["user_summary"] + summary["assistant_summary"])

    def test_invalid_request_returns_400(self) -> None:
        payload = {"messages": [{"role": "system", "content": "no user here"}]}

        status, _, body = self.request("POST", "/v1/chat/completions", payload)

        self.assertEqual(status, 400)
        self.assertEqual(json.loads(body)["error"]["type"], "invalid_request_error")

    def _stream_with_fake_env(self, prompt: str, env_overrides: dict[str, str]) -> tuple[int, str]:
        env = os.environ.copy()
        env.update(env_overrides)
        agent = OmpAgent(
            fixture_command(),
            heartbeat_interval_s=0.05,
            start_timeout_s=5.0,
            command_timeout_s=5.0,
            abort_timeout_s=2.0,
            process_factory=partial(OmpRpcProcess, env=env),
        )
        agent.start()
        self.addCleanup(agent.close)
        server = create_server("127.0.0.1", 0, OmpProxyService(agent))
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()

        def stop_server() -> None:
            server.shutdown()
            server.server_close()
            thread.join(timeout=2)

        self.addCleanup(stop_server)
        payload = {"model": "omp", "stream": True, "messages": [{"role": "user", "content": prompt}]}
        conn = http.client.HTTPConnection("127.0.0.1", server.server_address[1], timeout=5)
        conn.request(
            "POST",
            "/v1/chat/completions",
            body=json.dumps(payload).encode("utf-8"),
            headers={"Content-Type": "application/json"},
        )
        response = conn.getresponse()
        body = response.read().decode("utf-8")
        conn.close()
        return response.status, body

    def _assert_stream_reply(self, body: str, expected: str) -> None:
        data_lines = [line[6:] for line in body.splitlines() if line.startswith("data: ")]
        chunks = [json.loads(line) for line in data_lines[:-1]]
        content = "".join(
            chunk["choices"][0]["delta"].get("content", "") for chunk in chunks if chunk["choices"]
        )
        self.assertEqual(content, expected)

    def test_stream_sends_keepalives_while_omp_is_silent(self) -> None:
        status, body = self._stream_with_fake_env("slow", {"FAKE_OMP_SLOW_SECONDS": "0.25"})

        self.assertEqual(status, 200)
        self.assertIn(": keepalive", body)
        self._assert_stream_reply(body, "Slow done.")

    def test_stream_sends_keepalives_while_omp_streams_events(self) -> None:
        status, body = self._stream_with_fake_env("noisy", {"FAKE_OMP_NOISY_SECONDS": "0.30"})

        self.assertEqual(status, 200)
        self.assertIn(": keepalive", body)
        self._assert_stream_reply(body, "Noisy done.")


if __name__ == "__main__":
    unittest.main()
