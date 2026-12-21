"""Reconcile offline replay CSVs and, optionally, one run's structured JSON log."""
import argparse
import csv
import json
from collections import Counter
from pathlib import Path


# First value is counted. Other listed values are known negatives.
LEDGER_FIELDS = {
    "retries": ("retry", ("true", "false")),
    "probes": ("kind", ("probe", "work", "generation")),
    "pending": ("status", ("pending", "done", "failed")),
}


def replay(directory):
    with (directory / "all_generations.csv").open(encoding="utf-8-sig") as source:
        generation_rows = list(csv.DictReader(source))
        generations = {row["generation_id"] for row in generation_rows}
        if len(generations) != len(generation_rows) or any(not k or k == "NA" for k in generations):
            raise ValueError("missing or duplicate generation ID")
    with (directory / "all_work_steps.csv").open(encoding="utf-8-sig") as source:
        rows = list(csv.DictReader(source))
    ids = {row["request_id"] for row in rows}
    if len(ids) != len(rows) or ids & generations or any(not k or k == "NA" for k in ids):
        raise ValueError("missing or duplicate work ID")
    work = {}
    shared = Counter()
    optional = Counter()
    for row in rows:
        ref = row["shared_with"]
        if ref != "none":
            if not ref or ref == "NA":
                raise ValueError("missing shared ID")
            shared[ref] += 1
            continue
        work[row["request_id"]] = row["success"]
    if shared.keys() - work.keys():
        raise ValueError("unresolved shared request or generation")
    for row in rows:
        if row["shared_with"] != "none" and work[row["shared_with"]] != row["success"]:
            raise ValueError("conflicting shared outcome")
    # Optional ledger has one row per physical request, including probes.
    ledger = directory / "request_ledger.csv"
    has_ledger = ledger.exists()
    if has_ledger:
        seen = set()
        with ledger.open(encoding="utf-8-sig") as source:
            for row in csv.DictReader(source):
                key = row["request_id"]
                if not key or key == "NA" or key in seen:
                    raise ValueError("invalid ledger request ID")
                expected = "work" if key in work else "generation" if key in generations else None
                if expected and row["kind"] != expected:
                    raise ValueError("ledger kind conflicts with replay ID")
                if key in ids and key not in work:
                    raise ValueError("shared row counted as a physical request")
                seen.add(key)
                optional["ledger_failed"] += row["status"] == "failed"
                for field, (column, allowed) in LEDGER_FIELDS.items():
                    value = row[column]
                    if value not in allowed:
                        optional[field + "_unknown"] += 1
                    elif value == allowed[0]:
                        optional[field] += 1
        if not (work.keys() | generations) <= seen:
            raise ValueError("incomplete ledger")
    return dict(ledger_rows=len(seen) if has_ledger else "NA",
                ledger_failed=optional["ledger_failed"] if has_ledger and not optional["pending_unknown"] else "NA",
                generations=len(generations), work=len(work), shared_rows=sum(shared.values()),
                shared_groups=len(shared), work_failed=sum(v == "false" for v in work.values()),
                work_unknown=sum(v not in ("true", "false") for v in work.values()),
                **{k: optional[k] if has_ledger and not optional[k + "_unknown"] else "NA"
                   for k in LEDGER_FIELDS})


def reconcile(lines):
    counts = Counter()
    attempts = {}
    waiting = {}
    projected = {}

    def attempt(key):
        return attempts.setdefault(key, {"starts": 0, "outcome": "NA", "reason": "NA",
                                         "adopted": "NA", "reject_reason": "NA",
                                         "save_result": "NA", "visible": "NA"})

    for line in lines:
        try:
            row = json.loads(line)
        except (json.JSONDecodeError, UnicodeDecodeError):
            row = None
        if not isinstance(row, dict) or not isinstance(row.get("session", 0), (str, int)):
            waiting.clear()
            projected.clear()
            counts["unparsed"] += 1
            continue
        if any(not isinstance(row.get(k, ""), str) for k in ("event", "mode", "tool", "reason")):
            sess = row.get("session")
            if sess:
                waiting.pop(sess, None)
                projected.pop(sess, None)
            else:
                waiting.clear()
                projected.clear()
            counts["unparsed"] += 1
            continue
        event = row.get("event")
        session = row.get("session")
        key = row.get("summary_attempt")
        if event in ("llm.request_start", "llm.request_done", "llm.request_error", "llm.budget_denied"):
            mode = row.get("mode", "NA")
            counts[event + "." + mode] += 1
            if event == "llm.request_done" and row.get("output_valid") is False:
                counts["invalid_output." + mode] += 1
            if mode == "sync" and isinstance(key, str) and key:
                record = attempt(key)
                if session:
                    prev_sess = record.setdefault("session", session)
                    if prev_sess != session:
                        record["ambiguous"] = True
                        record["outcome"] = "NA"
                        counts["cross_session_attempt"] += 1
                # One archive can contain multiple sequential sync requests.
                outcomes = record.setdefault("outcomes", [])
                if event == "llm.request_start":
                    if record["starts"] != len(outcomes):
                        record["ambiguous"] = True
                    record["starts"] += 1
                    record["outcome"] = "NA"
                elif len(outcomes) >= record["starts"]:
                    counts["duplicate_sync_outcome" if outcomes else "orphan_sync_outcome"] += 1
                    record["ambiguous"] = True
                    record["outcome"] = "NA"
                    outcomes.append(event)
                else:
                    outcomes.append(event)
                    if not record.get("ambiguous"):
                        record["outcome"] = event
            if event == "llm.request_start" and row.get("mode") == "stream" and session:
                projected[session] = waiting.pop(session, None)
            if row.get("mode") == "stream" and event != "llm.request_start":
                projected.pop(session, None)
        elif event == "compact.projection":
            pair = projected.pop(session, None)
            if pair and pair[0] and pair[0] == row.get("tail_start_id"):
                present = row.get("summary_present")
                if isinstance(present, bool):
                    attempts[pair[1]]["visible"] = present
        elif event in ("compact.auto_done", "run.iter_llm_done"):
            counts[event] += 1
        elif event == "compact.summary":
            if not isinstance(key, str) or not key or "terminal" in attempt(key):
                counts["invalid_attempt"] += 1
            else:
                record = attempt(key)
                record["terminal"] = True
                for name in ("reason", "adopted", "reject_reason", "save_result", "tail_start_id",
                             "trigger", "mode", "request_ms", "request_started", "generated"):
                    record[name] = row.get(name, "NA")
                for legacy in ("pre_auto_reason", "pre_auto_ms", "cold_ms"):
                    if legacy in row:
                        record[legacy] = row[legacy]
                if session and record["save_result"] == "saved":
                    waiting[session] = (row.get("tail_start_id"), key)
                counts["summary." + row.get("reason", "NA")] += 1
        elif event == "tool.exec_start":
            counts["start." + row.get("tool", "NA")] += 1
        elif event == "tool.exec_done":
            result = row.get("ok")
            status = "ok" if result is True else "failed" if result is False else "unknown"
            counts[status + "." + row.get("tool", "NA")] += 1
    for mode in ("sync", "stream"):
        start = "llm.request_start." + mode
        outcomes_total = sum(
            counts["llm." + e + "." + mode] for e in ("request_done", "request_error", "budget_denied"))
        if start in counts or outcomes_total:
            diff = counts[start] - outcomes_total
            counts["unmatched." + mode] = max(0, diff)
            if diff < 0:
                counts["extra_outcome." + mode] = -diff
    for key in list(counts):
        if key.startswith("start."):
            tool = key[6:]
            diff = counts[key] - sum(counts[s + tool] for s in ("ok.", "failed.", "unknown."))
            counts["unmatched_tool." + tool] = max(0, diff)
            if diff < 0:
                counts["extra_tool_outcome." + tool] = -diff
    return dict(counts, attempts=attempts)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("directory", type=Path)
    parser.add_argument("--log", type=Path)
    args = parser.parse_args()
    result = {"csv": replay(args.directory)}
    if args.log:
        with args.log.open("rb") as source:
            result["observed"] = reconcile(source)
    print(json.dumps(result, indent=2, sort_keys=True))
