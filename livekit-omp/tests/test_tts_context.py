from __future__ import annotations

import unittest

from livekit_omp.tts_context import (
    DELIVERY_INSTRUCTIONS,
    ContextTTS,
    choose_delivery,
)


class TestChooseDelivery(unittest.TestCase):
    def test_neutral_when_no_cues(self):
        self.assertEqual(choose_delivery("The sky is blue and the grass is green."), "neutral")

    def test_urgent_warning_dominates(self):
        # A warning plus a positive word still resolves to urgent by priority.
        self.assertEqual(
            choose_delivery("Warning: the build failed, but great job fixing it."), "urgent"
        )

    def test_lively_on_success(self):
        self.assertEqual(choose_delivery("Great news, the task finished successfully."), "lively")

    def test_soft_on_reassurance(self):
        self.assertEqual(choose_delivery("Sorry, don't worry, it's okay, take your time."), "soft")

    def test_serious_on_analysis(self):
        self.assertEqual(
            choose_delivery("Note that the conclusion follows from the analysis precisely."),
            "serious",
        )

    def test_distinct_cues_not_occurrences(self):
        # Four occurrences of one urgent cue lose to three distinct lively cues.
        self.assertEqual(
            choose_delivery("urgent urgent urgent urgent great done complete"), "lively"
        )

    def test_priority_breaks_score_tie(self):
        # One urgent cue and one lively cue tie on score; urgent wins by priority.
        self.assertEqual(choose_delivery("warning, great job"), "urgent")

    def test_every_mode_has_an_instruction(self):
        for mode in ("neutral", "urgent", "lively", "soft", "serious"):
            self.assertIn(mode, DELIVERY_INSTRUCTIONS)
            self.assertTrue(DELIVERY_INSTRUCTIONS[mode].strip())


class TestContextTTSSynthesize(unittest.IsolatedAsyncioTestCase):
    async def test_sets_instruction_before_delegating(self):
        tts = ContextTTS(
            base_url="http://127.0.0.1:8003/v1",
            api_key="test",
            model="Qwen3-TTS-12Hz-1.7B-CustomVoice",
            voice="ryan",
        )
        tts.synthesize("Warning: the build failed.")
        self.assertEqual(tts._opts.instructions, DELIVERY_INSTRUCTIONS["urgent"])
        tts.synthesize("The sky is blue.")
        self.assertEqual(tts._opts.instructions, DELIVERY_INSTRUCTIONS["neutral"])


if __name__ == "__main__":
    unittest.main()