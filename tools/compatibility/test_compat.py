"""隔离运行 python3 -I -B tools/compatibility/test_compat.py。"""

from contextlib import redirect_stderr, redirect_stdout
import copy
import importlib.util
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch


HERE = Path(__file__).resolve().parent
SPEC = importlib.util.spec_from_file_location("compat", HERE / "compat.py")
compat = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(compat)
BASE = HERE / "samples" / "meadow-v1.json"
REEF = HERE / "samples" / "reef-v1.json"
UPDATED = HERE / "samples" / "reef-v2.json"
RESPONSES = HERE / "samples" / "meadow-responses.json"


def run(*args):
    stdout, stderr = io.StringIO(), io.StringIO()
    with redirect_stdout(stdout), redirect_stderr(stderr):
        try:
            result = compat.main([str(a) for a in args])
        except SystemExit as exc:
            result = exc.code
    return result, stdout.getvalue(), stderr.getvalue()


class OfflineCompatibilityTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.dest = Path(directory.name) / "sample.json"
        self.new = [
            "record", self.dest, "--provider", "ridge-demo", "--model", "stone-chat",
            "--protocol", "messages", "--version", "v1.2.0", "--date", "2026-12-02",
        ]

    def save(self, sample):
        self.dest.write_text(json.dumps(sample), encoding="utf-8")

    def test_all_commands_are_offline(self):
        with patch("socket.socket", side_effect=AssertionError("不应打开网络连接")):
            code, text, _ = run("check", "--complete")
            self.assertEqual(code, 0)
            self.assertIn(f"共 {len(list(BASE.parent.glob('*.json')))} 条", text)
            self.assertEqual(run(*self.new, "--errors-limit-status", "429")[0], 0)
            self.assertEqual(run("compare", BASE, self.dest)[0], 0)

    def test_partial_record_and_no_overwrite(self):
        code, _, error = run(*self.new, "--stream-format", "sse", "--stream-end", "message_stop",
                             "--errors-limit-status", "429")
        self.assertEqual((code, error), (0, ""))
        original = self.dest.read_bytes()
        saved = json.loads(original)
        self.assertEqual(saved["errors"]["limit_status"], 429)
        self.assertIsNone(saved["usage"]["placement"])
        self.assertEqual(run("check", self.dest)[0], 0)
        code, text, _ = run("check", self.dest, "--complete")
        self.assertEqual(code, 2)
        self.assertIn("usage.placement", text)
        self.assertEqual(run(*self.new, "--stream-format", "ndjson")[0], 2)
        self.assertEqual(self.dest.read_bytes(), original)

    def test_invalid_record_never_creates_a_file(self):
        for extra in ([], ["--errors-invalid-status", "40"], ["--tools-result", "wrong"],
                      ["--stream-format", "buffered", "--stream-end", "done"]):
            with self.subTest(extra=extra):
                self.assertEqual(run(*self.new, *extra)[0], 2)
                self.assertFalse(self.dest.exists())

    def test_multiple_providers_and_models_with_field_paths(self):
        code, output, err = run("compare", BASE, REEF, UPDATED, RESPONSES, "--json", "--fail-on-diff")
        self.assertEqual((code, err), (1, ""))
        report = json.loads(output)
        self.assertEqual(report["baseline"]["model"], "stone-chat")
        older, newer, native = report["comparisons"]
        self.assertEqual(older["candidate"]["provider"], "reef-demo")
        self.assertEqual(newer["candidate"]["version"], "v2")
        self.assertEqual(native["candidate"]["model"], "stone-reason")
        self.assertEqual(native["candidate"]["protocol"], "responses")
        self.assertEqual(native["candidate"]["date"], "2026-12-01")
        changes = {row["field"]: row for row in older["differences"]}
        self.assertEqual(changes["stream.end"]["candidate"], "eof")
        self.assertEqual(changes["tools.calls"]["baseline"], "parallel")
        self.assertEqual(changes["usage.cache"]["candidate"], "omitted")
        self.assertEqual(changes["errors.invalid_status"]["candidate"], 422)
        self.assertEqual(native["not_applicable"], ["tools.arguments", "tools.result"])
        self.assertEqual(native["compared"], 13)
        self.assertEqual(native["unmeasured"], [])

    def test_directory_including_baseline(self):
        code, out, _ = run("compare", BASE, BASE.parent, "--json")
        self.assertEqual(code, 0)
        self.assertEqual(len(json.loads(out)["comparisons"]), len(list(BASE.parent.glob("*.json"))) - 1)
        self.save(compat.read_sample(BASE))
        self.assertEqual(run("compare", self.dest, self.dest.parent)[0], 2)
        self.assertEqual(run("compare", BASE, self.dest)[0], 2)

    def test_version_comparison_markdown(self):
        code, out, err = run("compare", REEF, UPDATED)
        self.assertEqual((code, err), (0, ""))
        self.assertIn("| `usage.placement` | non_stream_only | last_event |", out)
        self.assertIn("| `errors.retry_after` | missing | seconds |", out)

    def test_unmeasured_does_not_imply_a_difference(self):
        sample = compat.read_sample(BASE)
        sample["date"] = "2026-12-03"
        sample["usage"]["total"] = None
        self.save(sample)
        code, out, _ = run("compare", BASE, self.dest, "--json", "--fail-on-diff")
        self.assertEqual(code, 0)
        change = json.loads(out)["comparisons"][0]
        self.assertEqual(change["differences"], [])
        self.assertEqual(change["compared"], 14)
        self.assertEqual(change["unmeasured"], [
            {"field": "usage.total", "baseline": "matches", "candidate": None},
        ])
        sample["usage"]["total"] = "mismatch"
        self.save(sample)
        self.assertEqual(run("compare", BASE, self.dest, "--fail-on-diff")[0], 1)

    def test_no_data_is_distinct_from_not_applicable(self):
        sample = compat.read_sample(BASE)
        sample["stream"] = {"format": "unsupported", "delta": None, "end": None}
        sample["errors"]["stream_failure"] = None
        sample["usage"] = {"placement": "missing", "fields": None, "cache": None, "total": None}
        self.save(sample)
        code, out, _ = run("check", self.dest, "--complete")
        self.assertEqual(code, 0)
        self.assertIn("不适用 6 项", out)

    def test_typed_fields_and_contradictions(self):
        original = compat.read_sample(BASE)
        bad_values = [
            ("schema_version", True), ("schema_version", 2), ("version", "draft"),
            ("date", "2026-02-29"), ("date", "20261201"), ("protocol", "other"),
            ("model", "bad label"), ("provider", "https://example.invalid"),
            ("errors.invalid_status", "400"), ("errors.limit_status", True),
            ("errors.limit_status", 600), ("errors.limit_shape", {"text": "private"}),
            ("stream.format", "buffered"), ("tools.calls", "unsupported"),
            ("usage.placement", "missing"), ("tools.arguments", ["unexpected"]),
        ]
        for field, value in bad_values:
            with self.subTest(field=field):
                sample = copy.deepcopy(original)
                parts = field.split(".")
                obj = sample if len(parts) == 1 else sample[parts[0]]
                obj[parts[-1]] = value
                self.save(sample)
                self.assertEqual(run("check", self.dest)[0], 2)
        original["stream"] = {"format": "buffered", "delta": None, "end": None}
        original["errors"]["stream_failure"] = None
        self.save(original)
        self.assertIn("usage.placement", run("check", self.dest)[2])

    def test_no_raw_text_or_unknown_fields_echoed(self):
        marker = "DO_NOT_PUBLISH_THIS_FIXTURE"
        for field in ("prompt", "api_key", "messages", "raw_response", marker):
            sample = compat.read_sample(BASE)
            sample["tools"][field] = marker
            self.save(sample)
            code, out, err = run("check", self.dest)
            self.assertEqual(code, 2)
            self.assertNotIn(marker, out + err)
        code, out, err = run(*self.new, "--raw-body", marker)
        self.assertEqual(code, 2)
        self.assertNotIn(marker, out + err)

    def test_reject_missing_duplicate_invalid_or_oversized_input(self):
        self.assertEqual(run("check", self.dest.parent)[0], 2)
        sample = compat.read_sample(BASE)
        del sample["stream"]["end"]
        self.save(sample)
        self.assertIn("end", run("check", self.dest)[2])
        for raw in (b'{"date":1,"date":2}', b'{', b'[]', b'\xff', b' ' * 65537):
            self.dest.write_bytes(raw)
            self.assertEqual(run("check", self.dest)[0], 2)
        self.save(compat.read_sample(BASE))
        self.assertIn("完全重复", run("check", BASE, self.dest)[2])


class MockExtractionTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.dest = Path(directory.name) / "summary.json"
        self.stream = self.dest.with_name("mock.sse")
        self.plain = self.dest.with_name("mock.json")
        self.command = ["extract", self.dest, "--version", "v1", "--date", "2026-12-15"]
        self.marker = "PRIVATE_TEST_MARKER"
        self.usage = {"prompt_tokens": 12345, "completion_tokens": 5, "total_tokens": 12350}

    def chunk(self, **delta):
        return {"object": "chat.completion.chunk", "model": self.marker, "id": self.marker,
                "choices": [{"index": 0, "delta": delta}]}

    def sse(self, *data, done=True):
        frames = [": heartbeat", *("data: " + json.dumps(obj) for obj in data)]
        if done:
            frames.append("data: [DONE]")
        self.stream.write_text("\r\n\r\n".join(frames) + "\r\n\r\n", encoding="utf-8")

    def response(self, **body):
        obj = {"object": "chat.completion", "model": self.marker,
               "choices": [{"index": 0, "message": {"role": "assistant", **body}, "finish_reason": "stop"}],
               "usage": self.usage}
        self.plain.write_text(json.dumps(obj), encoding="utf-8")

    def extract(self, *extra):
        code, stdout, stderr = run(*self.command, *extra)
        self.assertEqual((code, stderr), (0, ""))
        output = self.dest.read_text(encoding="utf-8")
        self.assertNotIn(self.marker, output + stdout + stderr)
        self.assertNotIn("12345", output)
        self.assertEqual(run("check", self.dest)[0], 0)
        self.assertEqual(run("check", "--complete", self.dest)[0], 2)
        return json.loads(output)

    def test_mockupstream_text_and_usage_stay_offline(self):
        self.usage["prompt_tokens_details"] = {"cached_tokens": 10}
        self.sse(self.chunk(content="1"), self.chunk(content=self.marker),
                 {"choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}]},
                 {"choices": [], "usage": self.usage})
        with patch("socket.socket", side_effect=AssertionError("unexpected connection")):
            sample = self.extract("--stream", self.stream, "--provider", "ridge")
            self.assertEqual(sample["provider"], "mock-ridge")
            self.assertEqual((sample["protocol"], sample["model"]), ("chat_completions", "mock-chat"))
            self.assertEqual(sample["stream"], {"format": "sse", "delta": "incremental", "end": "done"})
            self.assertEqual(sample["usage"], {"fields": "prompt_completion", "cache": "included",
                                                "total": "matches", "placement": "last_event"})
            self.assertTrue(all(v is None for v in sample["tools"].values()))
            self.assertTrue(all(v is None for v in sample["errors"].values()))
            code, output, _ = run("compare", BASE, self.dest, "--json")
            self.assertEqual(code, 0)
            self.assertEqual(json.loads(output)["comparisons"][0]["compared"], 7)
            self.assertEqual(run(*self.command, "--stream", self.stream)[0], 2)
            self.assertEqual(compat.read_sample(self.dest), sample)

    def test_mockupstream_tool_fragments(self):
        def call(part):
            return self.chunk(tool_calls=[{"index": 0, "function": {"arguments": part}}])

        self.sse(self.chunk(role="assistant", content=None, tool_calls=[
            {"index": 0, "type": "function", "id": self.marker, "function": {"name": self.marker, "arguments": ""}}
        ]), call('{"x":"'), call(self.marker + '"}'),
            {"choices": [{"delta": {}, "finish_reason": "tool_calls"}]})
        sample = self.extract("--stream", self.stream)
        self.assertEqual(sample["tools"], {"calls": "single", "arguments": "json_fragments", "result": None})
        self.assertIsNone(sample["stream"]["delta"])
        self.assertIsNone(sample["usage"]["placement"])

    def test_parallel_arguments_reassembled_by_call_index(self):
        def part(i, text):
            return {"index": i, "function": {"arguments": text}}

        self.sse(self.chunk(tool_calls=[part(0, '{"x":'), part(1, '{"y":')]),
                 self.chunk(tool_calls=[part(1, '42}'), part(0, '[] }')]))
        sample = self.extract("--stream", self.stream)
        self.assertEqual(sample["tools"], {"calls": "parallel", "arguments": "json_fragments", "result": None})

    def test_normal_response_does_not_imply_stream_support(self):
        self.usage["total_tokens"] = 1
        self.response(content=None, tool_calls=[{"function": {"name": self.marker, "arguments": "{}"}}])
        sample = self.extract("--response", self.plain)
        self.assertTrue(all(v is None for v in sample["stream"].values()))
        self.assertEqual(sample["usage"], {"fields": "prompt_completion", "cache": "omitted",
                                            "total": "mismatch", "placement": None})
        self.assertEqual(sample["tools"], {"calls": "single", "arguments": "json_string", "result": None})

    def test_no_usage_without_both_responses_stays_unknown(self):
        self.sse(self.chunk(content="A"))
        self.plain.write_text('{"choices":[{"message":{"role":"assistant","content":"A"}}]}')
        self.assertEqual(run(*self.command, "--response", self.plain)[0], 2)
        self.assertFalse(self.dest.exists())
        sample = self.extract("--stream", self.stream, "--response", self.plain, "--expect-stream-usage")
        self.assertEqual(sample["usage"], {"fields": None, "total": None, "cache": None, "placement": "missing"})
        self.assertIsNone(sample["stream"]["delta"])

    def test_combined_observations_and_multiline_event(self):
        self.stream.write_text('event: message\ndata: {"choices":\ndata: [{"delta":{"content":"A"}}]}\n\n'
                               'data: {"choices":[{"delta":{"content":"AB"},"finish_reason":"stop"}]}\n\n')
        self.response(content=None, tool_calls=[{"function": {"arguments": {"x": self.marker}}}])
        sample = self.extract("--stream", self.stream, "--response", self.plain)
        self.assertIsNone(sample["usage"]["placement"])
        self.dest.unlink()
        sample = self.extract("--stream", self.stream, "--response", self.plain, "--expect-stream-usage")
        self.assertEqual(sample["stream"], {"format": "sse", "delta": "snapshot", "end": "eof"})
        self.assertEqual(sample["usage"]["placement"], "non_stream_only")
        self.assertEqual(sample["tools"]["arguments"], "json_object")

    def test_placement_and_separate_cache_totals(self):
        usage = {"input_tokens": 2, "output_tokens": 4, "cache_read_input_tokens": 3,
                 "cache_creation_input_tokens": 5, "total_tokens": 14}
        self.sse({**self.chunk(content="a"), "usage": usage}, {**self.chunk(content="b"), "usage": usage})
        self.response(content=self.marker)
        sample = self.extract("--stream", self.stream, "--response", self.plain)
        self.assertEqual(sample["usage"], {"fields": "input_output", "cache": "separate",
                                            "total": "matches", "placement": "per_chunk"})

    def test_error_chunk_and_unfinished_stream_are_not_normal_results(self):
        for signal in ("error_chunk", "error_event", None):
            with self.subTest(signal=signal):
                self.sse(self.chunk(content=self.marker), done=False)
                if signal:
                    with self.stream.open("a", encoding="utf-8") as fh:
                        if signal == "error_event":
                            fh.write("event: error\n")
                        fh.write("data: " + json.dumps({"error": {"message": self.marker}}) + "\n\n")
                sample = self.extract("--stream", self.stream)
                self.assertEqual(sample["errors"]["stream_failure"], signal)
                self.assertEqual(sample["stream"]["end"], None if signal else "missing")
                self.assertIsNone(sample["stream"]["delta"])
                self.assertIsNone(sample["usage"]["placement"])
                self.dest.unlink()

    def test_malformed_arguments_are_not_echoed(self):
        self.response(tool_calls=[{"function": {"arguments": self.marker}}])
        self.assertEqual(self.extract("--response", self.plain)["tools"]["arguments"], "malformed")

    def test_bad_inputs_do_not_create_records_or_print_payloads(self):
        self.assertEqual(run(*self.command)[0], 2)
        self.assertEqual(run(*self.command, "--stream", "https://example.invalid/mock")[0], 2)
        self.assertEqual(run(*self.command, "--response", self.dest.parent)[0], 2)
        self.sse(self.chunk(content=self.marker))
        self.assertEqual(run(*self.command, "--stream", self.stream, "--provider", "sk-example")[0], 2)
        self.assertEqual(run(*self.command, "--response", self.stream, "--expect-stream-usage")[0], 2)
        for data in (
            "data: [DONE]", "event: message", "data: " + self.marker, "Authorization: " + self.marker,
            'data: {"choices":[],"choices":[]}', 'data: {"messages":[{"role":"user"}]}',
            'data: {"choices":[{"delta":{"role":"user"}}]}', 'data: {"choices":[{"delta":{}},{"delta":{}}]}',
            'data: {"choices":[{"delta":{"api_key":"' + self.marker + '"}}]}',
            'data: {"choices":[],"usage":{"total_tokens":9}}', 'data: {"choices":[{"delta":{"content":NaN}}]}',
            'data: {"choices":[{"delta":{},"finish_reason":true}]}',
            'data: {"choices":[{"delta":{"tool_calls":[{"index":3,"function":{}}]}}]}\n\ndata: [DONE]',
            'data: {"choices":[{"delta":{}}],"usage":{"prompt_tokens":false,"completion_tokens":1}}',
            'data: {"type":"response.completed"}', "x" * (1024 * 1024 + 1), b"\xff",
        ):
            with self.subTest(length=len(data)):
                self.stream.write_bytes(data if isinstance(data, bytes) else data.encode())
                code, out, err = run(*self.command, "--stream", self.stream)
                self.assertEqual(code, 2)
                self.assertNotIn(self.marker, out + err)
                self.assertFalse(self.dest.exists())


if __name__ == "__main__":
    unittest.main()
