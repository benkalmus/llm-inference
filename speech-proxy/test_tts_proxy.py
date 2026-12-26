import http.client
import json
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from tts_proxy import SpeechProxyHandler, normalize_request, sanitize_speech_text


def start_server(handler):
    server = ThreadingHTTPServer(("127.0.0.1", 0), handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    return server, thread


class SanitizeSpeechTextTests(unittest.TestCase):
    def test_strips_fenced_code_and_markdown(self) -> None:
        text = (
            "## Fix\n"
            "Set `speech.enabled` and see [the docs](https://example.test/docs).\n"
            "```python\nprint('secret')\n```\n"
            "Done."
        )

        result = sanitize_speech_text(text)

        self.assertEqual(result, "Fix Set the code and see the docs. Done.")

    def test_strips_table_but_keeps_prose(self) -> None:
        text = "The results are below.\n| name | score |\n| --- | --- |\n| a | 1 |\nThat is all."

        result = sanitize_speech_text(text)

        self.assertEqual(result, "The results are below. That is all.")

    def test_replaces_raw_json_only_reply(self) -> None:
        text = '{"status": "ok", "count": 3}'

        result = sanitize_speech_text(text)

        self.assertEqual(result, "I've put the raw output in the reply.")

    def test_replaces_code_only_reply(self) -> None:
        text = "```python\nprint('hello')\n```"

        result = sanitize_speech_text(text)

        self.assertEqual(result, "I've put the code in the reply.")


class NormalizeRequestTests(unittest.TestCase):
    def test_maps_unknown_voice_and_drops_speed(self) -> None:
        request = normalize_request(
            {
                "input": "Hello there.",
                "model": "old-model",
                "voice": "am_michael",
                "speed": 1.2,
                "response_format": "mp3",
            }
        )

        self.assertEqual(
            request,
            {
                "input": "Hello there.",
                "model": "Qwen3-TTS-12Hz-1.7B-CustomVoice",
                "voice": "ryan",
                "language": "en",
                "instructions": "Speak clearly and naturally at a slightly brisk conversational pace, in a steady warm voice.",
                "response_format": "wav",
            },
        )

    def test_keeps_pcm_stream_and_known_voice(self) -> None:
        request = normalize_request(
            {
                "input": "Hello there.",
                "voice": "ryan",
                "response_format": "pcm",
                "stream_format": "sse",
                "seed": 42,
            }
        )

        self.assertEqual(request["voice"], "ryan")
        self.assertEqual(request["response_format"], "pcm")
        self.assertEqual(request["stream_format"], "sse")
        self.assertEqual(request["seed"], 42)


class TTSProxyTests(unittest.TestCase):
    def setUp(self) -> None:
        handler = type(
            "TestTTSHandler",
            (SpeechProxyHandler,),
            {"backend_url": "http://127.0.0.1:1"},
        )
        self.server, self.thread = start_server(handler)
        self.port = self.server.server_address[1]

    def tearDown(self) -> None:
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=2)

    def test_health_and_models_answer_locally(self) -> None:
        conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=5)
        conn.request("GET", "/health")
        response = conn.getresponse()
        self.assertEqual(response.status, 200)
        self.assertEqual(json.loads(response.read())["status"], "ok")
        conn.request("GET", "/v1/models")
        response = conn.getresponse()
        self.assertEqual(response.status, 200)
        payload = json.loads(response.read())
        self.assertEqual(payload["data"][0]["id"], "Qwen3-TTS-12Hz-1.7B-CustomVoice")
        conn.close()

    def test_normalizes_request_and_forwards_to_backend(self) -> None:
        received = {}

        class UpstreamHandler(BaseHTTPRequestHandler):
            def do_POST(self) -> None:
                length = int(self.headers.get("Content-Length", "0"))
                received["path"] = self.path
                received["body"] = json.loads(self.rfile.read(length))
                body = b"RIFFfake"
                self.send_response(200)
                self.send_header("Content-Type", "audio/wav")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, fmt: str, *args) -> None:
                pass

        upstream, upstream_thread = start_server(UpstreamHandler)
        upstream_url = f"http://127.0.0.1:{upstream.server_address[1]}"
        self.server.RequestHandlerClass.backend_url = upstream_url

        payload = json.dumps(
            {
                "input": "Hello **world**.",
                "voice": "unknown",
                "response_format": "mp3",
            }
        ).encode("utf-8")
        conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=5)
        conn.request(
            "POST",
            "/v1/audio/speech",
            body=payload,
            headers={"Content-Type": "application/json"},
        )
        response = conn.getresponse()
        self.assertEqual(response.status, 200)
        self.assertEqual(response.read(), b"RIFFfake")
        conn.close()

        upstream.shutdown()
        upstream.server_close()
        upstream_thread.join(timeout=2)

        self.assertEqual(received["path"], "/v1/audio/speech")
        self.assertEqual(received["body"]["input"], "Hello world.")
        self.assertEqual(received["body"]["voice"], "ryan")
        self.assertEqual(received["body"]["response_format"], "wav")


if __name__ == "__main__":
    unittest.main()
