import json
import tempfile
import unittest
from pathlib import Path

from audit_compaction import reconcile, replay


class AuditTest(unittest.TestCase):
    def test_projection(self):
        def event(name, **fields):
            return json.dumps(dict(event=name, session=1, **fields))

        rows = [
            event("llm.request_start", mode="sync", summary_attempt="a"),
            event("llm.request_done", mode="sync", summary_attempt="a"),
            event("compact.summary", summary_attempt="a", tail_start_id=4, save_result="saved"),
            event("llm.request_start", mode="stream"),
            event("compact.projection", tail_start_id=4, summary_present=False),
            event("compact.summary", summary_attempt="b", tail_start_id=4, save_result="saved"),
            event("llm.request_start", mode="stream"),
            event("compact.projection", tail_start_id=4, summary_present=True),
        ]
        got = reconcile(rows + [rows[2], "{", "null"])
        self.assertEqual(got["invalid_attempt"], 1)
        self.assertEqual(got["unparsed"], 2)
        self.assertEqual(got["attempts"]["a"]["outcome"], "llm.request_done")
        self.assertIs(got["attempts"]["a"]["visible"], False)
        self.assertIs(got["attempts"]["b"]["visible"], True)
        self.assertEqual(reconcile(rows[:-1])["attempts"]["b"]["visible"], "NA")
        self.assertEqual(reconcile(rows[:-1] + [event("llm.request_start", mode="stream"),
                                                rows[-1]])["attempts"]["b"]["visible"], "NA")

    def test_truncation_and_duplicates(self):
        rows = [json.dumps(dict(session=2, event="compact.summary", summary_attempt="x",
                                save_result="saved", tail_start_id=8)),
                json.dumps(dict(session=2, event="llm.request_start", mode="stream")),
                json.dumps(dict(session=2, event="compact.projection", tail_start_id=8,
                                summary_present=True))]
        for gap in [b"\xff", '{"session":[]}', '{"event":"llm.request_error","mode":"stream","session":2}']:
            got = reconcile(rows[:2] + [gap, rows[-1]])
            self.assertEqual(got["attempts"]["x"]["visible"], "NA")
        done = json.dumps(dict(event="llm.request_done", mode="sync", summary_attempt="x"))
        got = reconcile([done, done])
        self.assertEqual(got["attempts"]["x"]["outcome"], "NA")
        self.assertEqual(got["duplicate_sync_outcome"], 1)

    def test_sequential_requests(self):
        rows = [json.dumps(dict(session=1, summary_attempt="a", mode="sync", event="llm." + e))
                for e in ("request_start", "request_error", "request_start", "request_done")]
        got = reconcile(rows)
        self.assertNotIn("duplicate_sync_outcome", got)
        record = got["attempts"]["a"]
        self.assertEqual(record["outcomes"], ["llm.request_error", "llm.request_done"])
        self.assertEqual(record["outcome"], "llm.request_done")
        for incomplete in (rows[:-1], rows + rows[-1:], [rows[0], rows[2], rows[1], rows[3]], rows[-1:]):
            self.assertEqual(reconcile(incomplete)["attempts"]["a"]["outcome"], "NA")

    def test_snapshot(self):
        rows = [json.dumps(dict(event="tool.exec_start", tool="history")),
                json.dumps(dict(event="llm.request_start", mode="sync"))]
        got = reconcile(rows)
        self.assertEqual(got["unmatched_tool.history"], 1)
        self.assertEqual(got["unmatched.sync"], 1)
        self.assertNotIn("failed.history", got)

    def test_ledger(self):
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            (d / "all_generations.csv").write_text("generation_id\ng\n")
            (d / "all_work_steps.csv").write_text(
                "request_id,shared_with,success\nw,none,true\nx,w,true\n")
            self.assertEqual(replay(d)["pending"], "NA")
            ledger = d / "request_ledger.csv"
            data = ("request_id,retry,kind,status\ng,false,generation,done\n"
                    "w,false,work,done\np,true,probe,pending\n")
            ledger.write_text(data)
            got = replay(d)
            for field in ("probes", "retries", "pending", "shared_rows", "work"):
                self.assertEqual(got[field], 1)
            for bad in [data + "x,false,work,done\n", data.replace("w,false,work", "w,false,probe")]:
                ledger.write_text(bad)
                with self.assertRaises(ValueError):
                    replay(d)
            ledger.write_text(data + "w,false,work,done\n")
            with self.assertRaises(ValueError):
                replay(d)

    def test_no_negative_unmatched_and_reject_reason(self):
        rows = [
            json.dumps(dict(session=1, event="llm.request_start", mode="sync", summary_attempt="a")),
            json.dumps(dict(session=1, event="llm.request_done", mode="sync", summary_attempt="a", output_valid=False)),
            json.dumps(dict(session=1, event="llm.request_done", mode="sync", summary_attempt="a", output_valid=True)),
            json.dumps(dict(session=1, event="compact.summary", summary_attempt="a",
                            reason="success", adopted=False, reject_reason="capacity", save_result="saved",
                            tail_start_id=9, request_ms=80)),
        ]
        got = reconcile(rows)
        self.assertEqual(got["unmatched.sync"], 0)
        self.assertEqual(got["extra_outcome.sync"], 1)
        self.assertEqual(got["duplicate_sync_outcome"], 1)
        self.assertEqual(got["invalid_output.sync"], 1)
        self.assertEqual(got["attempts"]["a"]["reject_reason"], "capacity")
        self.assertEqual(got["attempts"]["a"]["request_ms"], 80)

    def test_cross_session_attempt_and_bad_line_isolation(self):
        rows = [
            json.dumps(dict(session=1, event="compact.summary", summary_attempt="s1", save_result="saved", tail_start_id=4)),
            json.dumps(dict(session=2, event="compact.summary", summary_attempt="s2", save_result="saved", tail_start_id=5)),
            json.dumps(dict(session=1, event="llm.request_start", mode="stream")),
            json.dumps(dict(session=2, event="llm.request_start", mode="stream")),
            # Malformed field on session 2 should NOT wipe session 1's projection tracking.
            json.dumps(dict(session=2, event=123)),
            json.dumps(dict(session=1, event="compact.projection", tail_start_id=4, summary_present=True)),
            json.dumps(dict(session=2, event="compact.projection", tail_start_id=5, summary_present=True)),
            # Cross-session summary_attempt collision
            json.dumps(dict(session=1, event="llm.request_start", mode="sync", summary_attempt="dup")),
            json.dumps(dict(session=2, event="llm.request_done", mode="sync", summary_attempt="dup")),
        ]
        got = reconcile(rows)
        self.assertIs(got["attempts"]["s1"]["visible"], True)
        self.assertEqual(got["attempts"]["s2"]["visible"], "NA")
        self.assertEqual(got["cross_session_attempt"], 1)
        self.assertEqual(got["attempts"]["dup"]["outcome"], "NA")


if __name__ == "__main__":
    unittest.main()
