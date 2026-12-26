from __future__ import annotations

import argparse
import asyncio
import audioop
import time
import wave
from pathlib import Path

from livekit import api, rtc

SAMPLE_RATE = 48000
CHANNELS = 1
FRAME_MS = 20
FRAME_SAMPLES = SAMPLE_RATE * FRAME_MS // 1000
FRAME_BYTES = FRAME_SAMPLES * 2


def read_wav_pcm_48k(path: Path) -> bytes:
    with wave.open(str(path), "rb") as wav:
        if wav.getsampwidth() != 2:
            raise ValueError(f"{path}: expected 16-bit PCM WAV")
        channels = wav.getnchannels()
        rate = wav.getframerate()
        data = wav.readframes(wav.getnframes())
    if channels == 2:
        data = audioop.tomono(data, 2, 0.5, 0.5)
    elif channels != 1:
        raise ValueError(f"{path}: unsupported channel count {channels}")
    if rate != SAMPLE_RATE:
        data, _ = audioop.ratecv(data, 2, 1, rate, SAMPLE_RATE, None)
    return data


def write_wav_pcm_48k(path: Path, data: bytes) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    with wave.open(str(path), "wb") as wav:
        wav.setnchannels(CHANNELS)
        wav.setsampwidth(2)
        wav.setframerate(SAMPLE_RATE)
        wav.writeframes(data)


def make_token(api_key: str, api_secret: str, room_name: str, identity: str) -> str:
    token = (
        api.AccessToken(api_key, api_secret)
        .with_identity(identity)
        .with_name(identity)
        .with_grants(api.VideoGrants(room_join=True, room=room_name))
        .to_jwt()
    )
    return token


class AudioClient:
    def __init__(
        self,
        url: str,
        api_key: str,
        api_secret: str,
        room_name: str,
        identity: str = "e2e-user",
    ) -> None:
        self.url = url
        self.api_key = api_key
        self.api_secret = api_secret
        self.room_name = room_name
        self.identity = identity

        self.room = rtc.Room()
        self.agent_connected = asyncio.Event()
        self.track_ready = asyncio.Event()
        self.capture = bytearray()
        self.capture_lock = asyncio.Lock()
        self.audio_seen = False
        self.first_sound_at: float | None = None
        self.last_loud_at: float | None = None
        self._stream_tasks: list[asyncio.Task[None]] = []
        self._source: rtc.AudioSource | None = None
        self._track: rtc.LocalAudioTrack | None = None

        self.room.on("participant_connected", self._on_participant_connected)
        self.room.on("track_subscribed", self._on_track_subscribed)

    def _on_participant_connected(self, participant: rtc.RemoteParticipant) -> None:
        self.agent_connected.set()

    def _on_track_subscribed(
        self,
        track: rtc.Track,
        publication: rtc.RemoteTrackPublication,
        participant: rtc.RemoteParticipant,
    ) -> None:
        if isinstance(track, rtc.RemoteAudioTrack):
            self.track_ready.set()
            self._stream_tasks.append(asyncio.create_task(self._consume_track(track)))

    async def _consume_track(self, track: rtc.RemoteAudioTrack) -> None:
        stream = rtc.AudioStream(track, sample_rate=SAMPLE_RATE, num_channels=CHANNELS)
        async for event in stream:
            frame = event.frame
            data = bytes(frame.data.cast("B"))
            rms = audioop.rms(data, 2) if data else 0
            async with self.capture_lock:
                self.capture.extend(data)
                if rms > 120:
                    if not self.audio_seen:
                        self.first_sound_at = time.monotonic()
                    self.audio_seen = True
                    self.last_loud_at = time.monotonic()

    async def connect(self, agent_timeout: float = 20.0, track_timeout: float = 20.0) -> None:
        token = make_token(
            self.api_key,
            self.api_secret,
            self.room_name,
            self.identity,
        )
        await self.room.connect(self.url, token)
        if self.room.remote_participants:
            self.agent_connected.set()
        await asyncio.wait_for(self.agent_connected.wait(), timeout=agent_timeout)
        self._source = rtc.AudioSource(
            SAMPLE_RATE,
            CHANNELS,
            queue_size_ms=10000,
        )
        self._track = rtc.LocalAudioTrack.create_audio_track("e2e-mic", self._source)
        options = rtc.TrackPublishOptions(source=rtc.TrackSource.SOURCE_MICROPHONE)
        await self.room.local_participant.publish_track(self._track, options)
        await asyncio.wait_for(self.track_ready.wait(), timeout=track_timeout)

    async def clear_capture(self) -> None:
        async with self.capture_lock:
            self.capture.clear()
            self.audio_seen = False
            self.first_sound_at = None
            self.last_loud_at = None

    async def capture_bytes(self) -> bytes:
        async with self.capture_lock:
            return bytes(self.capture)

    async def send_wav(self, path: Path, tail_silence_ms: int = 700) -> None:
        if self._source is None:
            raise RuntimeError("connect() must be called before send_wav()")
        data = read_wav_pcm_48k(path)
        silence = b"\x00" * ((SAMPLE_RATE * tail_silence_ms // 1000) * 2)
        data += silence
        for offset in range(0, len(data), FRAME_BYTES):
            chunk = data[offset : offset + FRAME_BYTES]
            if len(chunk) < FRAME_BYTES:
                chunk += b"\x00" * (FRAME_BYTES - len(chunk))
            frame = rtc.AudioFrame(
                chunk,
                SAMPLE_RATE,
                CHANNELS,
                FRAME_SAMPLES,
            )
            await self._source.capture_frame(frame)
        await self._source.wait_for_playout()

    async def wait_for_audio(self, timeout: float = 30.0, quiet_period: float = 1.5) -> bytes:
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            async with self.capture_lock:
                seen = self.audio_seen
                last_loud = self.last_loud_at
                data = bytes(self.capture)
            if seen and last_loud is not None and time.monotonic() - last_loud >= quiet_period:
                return data
            await asyncio.sleep(0.05)
        return await self.capture_bytes()

    async def close(self) -> None:
        for task in self._stream_tasks:
            task.cancel()
        if self._stream_tasks:
            await asyncio.gather(*self._stream_tasks, return_exceptions=True)
        await self.room.disconnect()


async def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--url", default="ws://127.0.0.1:7880")
    parser.add_argument("--api-key", default="devkey")
    parser.add_argument("--api-secret", default="secret")
    parser.add_argument("--room", required=True)
    parser.add_argument("--wav", type=Path)
    parser.add_argument("--output", type=Path)
    parser.add_argument("--timeout", type=float, default=30.0)
    args = parser.parse_args()

    client = AudioClient(args.url, args.api_key, args.api_secret, args.room)
    await client.connect()
    try:
        if args.wav:
            await client.send_wav(args.wav)
        data = await client.wait_for_audio(timeout=args.timeout)
        print(f"captured {len(data)} bytes ({len(data) / 2 / SAMPLE_RATE:.2f}s)")
        if args.output:
            write_wav_pcm_48k(args.output, data)
    finally:
        await client.close()


if __name__ == "__main__":
    asyncio.run(main())
