"""Build bench-supplement/feedback-scenarios/scenarios-v3.jsonl.

v3 = the published v2 scenario set (36 scenarios, unchanged semantics) plus the
resolver cross-tenant gate scenarios of review R1 / P3, and with the rollback
expectations upgraded to the non-vacuous R3 assertion (state_version).

The script is a one-off generator: the JSONL file it writes is the artifact.
"""

import json
import os

ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
SRC = os.path.join(ROOT, "bench-supplement", "feedback-scenarios", "scenarios-v2.jsonl")
DST = os.path.join(ROOT, "bench-supplement", "feedback-scenarios", "scenarios-v3.jsonl")

ALPHA = {
    "entry_id": "e_alpha",
    "content_hash": "hash_alpha",
    "entry_version": 1,
    "scope": "project:proj-alpha",
    "project_id": "proj-alpha",
    "ref": "docs/alpha.md#S~0",
    "doc": "docs/alpha.md",
    "status": "active",
}
BETA = {
    "entry_id": "e_beta",
    "content_hash": "hash_beta",
    "entry_version": 1,
    "scope": "project:proj-beta",
    "project_id": "proj-beta",
    "ref": "docs/beta.md#S~0",
    "doc": "docs/beta.md",
    "status": "active",
}

EMPTY_REPLAY = {
    "name": "full",
    "filter": {},
    "chain_verified": True,
    "fail_closed": False,
    "item_count": 0,
    "items": [],
    "states": {},
    "match_projection": True,
}


def negative_step(step_id, event, error_code, error_contains):
    return {
        "id": step_id,
        "action": "feedback",
        "event": event,
        "expect": {
            "error_code": error_code,
            "error_contains": error_contains,
            "appended": False,
            "applied": False,
            "idempotent": False,
            "seq": 0,
            "state_version": 0,
            "reason_codes": [],
            "stale_binding": False,
            "stale_seqs": [],
        },
    }


def feedback_event(trace_id, target_refs, key, entity="ent-gate"):
    return {
        "op": "feedback",
        "schema_version": "fb-v1",
        "trace_id": trace_id,
        "type": "up",
        "target_refs": target_refs,
        "entity_id": entity,
        "feedback_scope": "project:proj-alpha",
        "actor": "bench",
        "timestamp": 1000,
        "idempotency_key": key,
    }


def gap_event(trace_id, target_refs, key):
    return {
        "op": "feedback",
        "schema_version": "fb-v1",
        "trace_id": trace_id,
        "type": "gap",
        "target_refs": target_refs,
        "entity_id": "ent-gate",
        "feedback_scope": "project:proj-alpha",
        "reason": "missing content",
        "actor": "bench",
        "timestamp": 1000,
        "idempotency_key": key,
    }


def scenario(scenario_id, category, description, seed, steps):
    return {
        "schema_version": "fb-bench-v1",
        "id": scenario_id,
        "category": category,
        "description": description,
        "synthetic": True,
        "applied_to_runtime": False,
        "seed_entries": seed,
        "steps": steps,
        "expect_final": {"states": {}, "replays": [json.loads(json.dumps(EMPTY_REPLAY))]},
    }


NEW = []

# R1: the scope hint of a target must agree with the feedback scope.
NEW.append(scenario(
    "resolver-scope-hint-mismatch",
    "target resolution",
    "a target whose scope hint disagrees with the feedback scope is forbidden before any state is written",
    [ALPHA],
    [negative_step(
        "scope-hint-mismatch",
        feedback_event(
            "trace-resolver-scope-hint",
            [{
                "ref": ALPHA["ref"],
                "entry_id": ALPHA["entry_id"],
                "content_hash": ALPHA["content_hash"],
                "entry_version": ALPHA["entry_version"],
                "scope": "project:proj-beta",
                "project_id": ALPHA["project_id"],
                "doc": ALPHA["doc"],
            }],
            "resolver-scope-hint-key",
        ),
        "CROSS_SCOPE",
        "target scope project:proj-beta does not match feedback_scope project:proj-alpha",
    )],
))

# R1: the project_id hint of a target must agree with the feedback scope.
NEW.append(scenario(
    "resolver-project-hint-mismatch",
    "target resolution",
    "a target whose project_id hint disagrees with the feedback scope is forbidden before any state is written",
    [ALPHA],
    [negative_step(
        "project-hint-mismatch",
        feedback_event(
            "trace-resolver-project-hint",
            [{
                "ref": ALPHA["ref"],
                "entry_id": ALPHA["entry_id"],
                "content_hash": ALPHA["content_hash"],
                "entry_version": ALPHA["entry_version"],
                "scope": ALPHA["scope"],
                "project_id": "proj-beta",
                "doc": ALPHA["doc"],
            }],
            "resolver-project-hint-key",
        ),
        "CROSS_SCOPE",
        "target project_id proj-beta does not match feedback_scope project:proj-alpha",
    )],
))

# R1: an external entry_id without any hint must still be forbidden.
NEW.append(scenario(
    "resolver-external-entry-id-no-hints",
    "target resolution",
    "an entry_id of another project without scope or project hints is forbidden: hints may never be the precondition of a cross-tenant write",
    [ALPHA, BETA],
    [negative_step(
        "external-entry-id",
        feedback_event(
            "trace-resolver-external-entry",
            [{
                "ref": BETA["ref"],
                "entry_id": BETA["entry_id"],
                "content_hash": BETA["content_hash"],
                "entry_version": BETA["entry_version"],
            }],
            "resolver-external-entry-key",
        ),
        "CROSS_SCOPE",
        "target scope project:proj-beta does not match feedback_scope project:proj-alpha",
    )],
))

# R1: a ref that only exists in another scope is forbidden.
NEW.append(scenario(
    "resolver-ref-not-in-scope",
    "target resolution",
    "a gap whose ref exists only in another scope is forbidden instead of registering a foreign gap",
    [ALPHA, BETA],
    [negative_step(
        "ref-not-in-scope",
        gap_event(
            "trace-resolver-ref-not-in-scope",
            [{"ref": BETA["ref"], "scope": ALPHA["scope"], "project_id": ALPHA["project_id"], "doc": BETA["doc"]}],
            "resolver-ref-not-in-scope-key",
        ),
        "CROSS_SCOPE",
        "target ref docs/beta.md#S~0 is not visible in scope project:proj-alpha",
    )],
))

# P3: a contradicting entry_version hint is a conflict.
NEW.append(scenario(
    "resolver-entry-version-conflict",
    "target resolution",
    "an entry_version hint that contradicts the resolved entry snapshot is a version conflict",
    [ALPHA],
    [negative_step(
        "entry-version-conflict",
        feedback_event(
            "trace-resolver-entry-version",
            [{
                "ref": ALPHA["ref"],
                "entry_id": ALPHA["entry_id"],
                "content_hash": ALPHA["content_hash"],
                "entry_version": 2,
                "scope": ALPHA["scope"],
                "project_id": ALPHA["project_id"],
                "doc": ALPHA["doc"],
            }],
            "resolver-entry-version-key",
        ),
        "VERSION_MISMATCH",
        "target entry_version does not match entry snapshot",
    )],
))

# P3: a contradicting ref hint is a conflict.
NEW.append(scenario(
    "resolver-ref-conflict",
    "target resolution",
    "a ref hint that contradicts the entry snapshot identified by entry_id is a version conflict",
    [ALPHA],
    [negative_step(
        "ref-conflict",
        feedback_event(
            "trace-resolver-ref-conflict",
            [{
                "ref": "docs/other.md#S~0",
                "entry_id": ALPHA["entry_id"],
                "content_hash": ALPHA["content_hash"],
                "entry_version": ALPHA["entry_version"],
                "scope": ALPHA["scope"],
                "project_id": ALPHA["project_id"],
                "doc": "docs/other.md",
            }],
            "resolver-ref-conflict-key",
        ),
        "VERSION_MISMATCH",
        "target ref does not match entry snapshot",
    )],
))

# P3: a non-gap feedback may not reference a missing entry.
NEW.append(scenario(
    "resolver-entry-not-found",
    "negative_target_resolution",
    "a non-gap feedback whose entry_id does not exist is rejected as a missing target (only gaps may reference a missing ref)",
    [],
    [negative_step(
        "entry-not-found",
        feedback_event(
            "trace-resolver-entry-not-found",
            [{
                "ref": "docs/missing.md#S~0",
                "entry_id": "e_missing",
                "content_hash": "hash_missing",
                "entry_version": 1,
            }],
            "resolver-entry-not-found-key",
        ),
        "TARGET_NOT_FOUND",
        "entry_id not found: e_missing",
    )],
))


def main():
    rows = []
    with open(SRC, encoding="utf-8") as handle:
        for line in handle:
            line = line.strip()
            if not line:
                continue
            row = json.loads(line)
            # R3: the rollback expectation now also pins the state version that
            # must be restored (the hash alone could stay vacuous).
            rollback = row.get("expect_final", {}).get("rollback")
            if rollback is not None:
                rollback["state_version"] = rollback["to_version"]
            rows.append(row)
    for row in NEW:
        rows.append(row)
    with open(DST, "w", encoding="utf-8", newline="\n") as handle:
        for row in rows:
            handle.write(json.dumps(row, ensure_ascii=False, separators=(",", ":"), sort_keys=False))
            handle.write("\n")
    print("wrote %d scenarios to %s" % (len(rows), DST))


if __name__ == "__main__":
    main()
