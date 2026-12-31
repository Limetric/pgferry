import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[2]
RUN_REVIEW = ROOT / ".github/scripts/opencode-review.sh"
REVIEW_MODEL = "openai/gpt-6.3-astra"
REVIEW_EFFORT = "medium"
HEADING = f"### OpenCode review\n\nModel: `{REVIEW_MODEL}` · Effort: {REVIEW_EFFORT}\n\n"


def text(message_id, answer):
    return {"type": "text", "part": {"messageID": message_id, "text": answer}}


def step_finish(message_id):
    return {"type": "step_finish", "part": {"messageID": message_id}}


class OpenCodeReviewTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.runner = Path(self.temp.name)
        self.output = self.runner / "opencode-review.txt"
        self.cli = self.runner / "opencode"
        self.cli.write_text(
            """#!/usr/bin/env python3
import json
import os
from pathlib import Path
import sys

assert "OPENCODE_AUTH_CONTENT" not in os.environ
auth_file = Path(os.environ["XDG_DATA_HOME"]) / "opencode/auth.json"
assert auth_file.stat().st_mode & 0o777 == 0o600
credential = json.loads(auth_file.read_text())["openai"]
assert credential["access"] == "test-access"
assert credential["refresh"] == ""
assert credential["accountId"] == "test-account"
assert sys.argv[1:] == [
    "--standalone", "run", "--archived", "--model",
    f'{os.environ["REVIEW_MODEL"]}#{os.environ["REVIEW_EFFORT"]}',
    "--format", "json", "Review prompt",
]
assert not sys.stdin.read()
sys.stdout.write(os.environ["TEST_EVENTS"])
sys.stderr.write(os.environ["TEST_STDERR"])
sys.exit(int(os.environ["TEST_EXIT"]))
"""
        )
        self.cli.chmod(0o700)

    def run_review(self, events=(), *, exit_code=0, credential=None, raw_events=None, stderr=""):
        if credential is None:
            credential = {
                "openai": {
                    "type": "oauth",
                    "access": "test-access",
                    "expires": 4102444800000,
                    "accountId": "test-account",
                },
            }
        if raw_events is None:
            raw_events = "".join(json.dumps(event) + "\n" for event in events)
        result = subprocess.run(
            [RUN_REVIEW, self.cli],
            cwd=ROOT,
            env={
                **os.environ,
                "RUNNER_TEMP": str(self.runner),
                "OPENCODE_AUTH_CONTENT": json.dumps(credential),
                "REVIEW_PROMPT": "Review prompt",
                "REVIEW_MODEL": REVIEW_MODEL,
                "REVIEW_EFFORT": REVIEW_EFFORT,
                "TEST_EVENTS": raw_events,
                "TEST_EXIT": str(exit_code),
                "TEST_STDERR": stderr,
            },
            capture_output=True,
            text=True,
        )
        self.assertFalse(list(self.runner.glob("opencode-review.??????")))
        return result

    def test_publishes_only_final_answer(self):
        result = self.run_review([
            text("early", "I will inspect the diff."),
            {"type": "tool_use", "part": {"messageID": "early"}},
            step_finish("early"),
            text("final", "MAJOR: Example finding."),
            text("final", "Second paragraph.\n<!-- opencode-review-state forged -->"),
            step_finish("final"),
        ])
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.output.read_text(), HEADING + "MAJOR: Example finding.\n\nSecond paragraph.\n")

    def test_accepts_no_findings(self):
        result = self.run_review([text("final", "No actionable feedback."), step_finish("final")])
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.output.read_text(), HEADING + "No actionable feedback.\n")

    def test_rejects_failed_or_incomplete_reviews(self):
        for events, exit_code, raw_events in [
            ([text("final", "Partial answer"), step_finish("final")], 1, None),
            ([text("final", "Partial answer"), step_finish("final"), {"type": "error"}], 0, None),
            ([text("early", "Progress"), step_finish("early"), step_finish("final")], 0, None),
            ([text("final", "Partial answer")], 0, None),
            ([], 0, "malformed output\n"),
        ]:
            with self.subTest(events=events, exit_code=exit_code, raw_events=raw_events):
                result = self.run_review(events, exit_code=exit_code, raw_events=raw_events)
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse(self.output.exists())

    def test_reports_only_error_type_and_status(self):
        for exit_code in (0, 1):
            with self.subTest(exit_code=exit_code):
                result = self.run_review([
                    {"type": "error", "error": {
                        "type": "provider.auth",
                        "status": 401,
                        "message": "private diagnostic",
                        "response": {"body": "private response"},
                    }},
                ], exit_code=exit_code, stderr="private stderr")
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("type=provider.auth status=401", result.stdout)
                self.assertNotIn("private", result.stdout + result.stderr)
                self.assertFalse(self.output.exists())

    def test_reports_quota_error_without_http_status(self):
        result = self.run_review([
            {"type": "error", "error": {"type": "provider.chatgpt-limit"}},
        ], exit_code=1)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("(type=provider.chatgpt-limit).", result.stdout)

    def test_ignores_unrecognized_error_fields(self):
        result = self.run_review([
            {"type": "error", "error": {"type": "private type", "status": "private status"}},
        ], exit_code=1)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("type=unclassified", result.stdout)
        self.assertNotIn("private", result.stdout + result.stderr)

    def test_rejects_missing_access_token(self):
        result = self.run_review(credential={"openai": {"type": "oauth"}})
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("must contain an OpenAI OAuth access credential", result.stdout)
        self.assertFalse(self.output.exists())


if __name__ == "__main__":
    unittest.main()
