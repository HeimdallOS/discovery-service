#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
# Copyright The HeimdallOS Authors.
"""Run TLC on every model listed in models.json and write a report.

Each model names a TLA+ specification, a TLC configuration and the outcome
the configuration is expected to have: "hold" (no invariant is violated) or
"violation" of one named invariant. Hunting configurations, which describe the
code before a fix or a known limit, are expected to fail; checking them keeps
the model able to find the problem again.

The report follows the site report format (HeimdallOS/heimdallos.github.io,
reports/schema.json) with kind "verification". The script exits with status 1
when any model has an outcome other than the expected one.

Usage: run.py --jar tla2tools.jar [--out report.json] [--only NAME]
"""

import argparse
import datetime
import json
import os
import re
import subprocess
import sys
import tempfile
import time

HERE = os.path.dirname(os.path.abspath(__file__))


def git(*args):
    try:
        return subprocess.run(["git", *args], cwd=HERE, check=True, capture_output=True, text=True).stdout.strip()
    except (OSError, subprocess.CalledProcessError):
        return ""


def invariants_of(cfg_path):
    names, inside = [], False

    with open(cfg_path, encoding="utf-8") as f:
        for raw in f:
            line = raw.split("\\*", 1)[0].strip()
            if not line:
                continue
            keyword = line.split()[0]
            if keyword in ("INVARIANT", "INVARIANTS"):
                inside = True
                names += line.split()[1:]
            elif keyword.isupper() and keyword.isalpha():
                inside = False
            elif inside:
                names += line.split()

    return names


def description_of(cfg_path):
    """The first comment of a configuration that is not the licence header."""
    with open(cfg_path, encoding="utf-8") as f:
        for raw in f:
            line = raw.strip()
            if not line.startswith("\\*"):
                break
            text = line[2:].strip()
            if text and not text.startswith(("SPDX-License-Identifier", "Copyright")):
                return text
    return ""


def number(pattern, text):
    # progress lines repeat the counters; the last match is the final one
    found = re.findall(pattern, text)
    return int(found[-1].replace(",", "")) if found else None


def run_model(jar, model, workers):
    spec = os.path.join(HERE, model["spec"])
    cfg = os.path.join(HERE, model["config"])

    with tempfile.TemporaryDirectory() as meta:
        cmd = ["java", "-XX:+UseParallelGC", "-cp", jar, "tlc2.TLC", "-workers", str(workers),
               "-deadlock", "-cleanup", "-metadir", meta, "-config", cfg, spec]
        start = time.monotonic()
        proc = subprocess.run(cmd, cwd=os.path.dirname(spec), capture_output=True, text=True)
        seconds = round(time.monotonic() - start, 1)

    out = proc.stdout + proc.stderr
    violated = re.search(r"Invariant (\w+) is violated", out)

    if violated:
        outcome = "violation"
    elif "Model checking completed. No error has been found." in out:
        outcome = "hold"
    else:
        outcome = "error"

    expected = model["expect"]
    ok = outcome == expected and (outcome != "violation" or violated.group(1) == model.get("invariant"))

    trace = []
    if violated:
        trace = re.findall(r"^State \d+: <([^>]*)>", out, re.MULTILINE)
        trace = [re.sub(r" line \d+, col .*", "", step) for step in trace]

    return {
        "target": model["target"],
        "spec": model["spec"],
        "config": model["config"],
        "description": model.get("description") or description_of(cfg),
        "invariants": invariants_of(cfg),
        "expect": expected,
        "expectedInvariant": model.get("invariant"),
        "outcome": outcome,
        "violated": violated.group(1) if violated else None,
        "trace": trace,
        "ok": ok,
        "statesGenerated": number(r"([\d,]+) states generated", out),
        "distinctStates": number(r"([\d,]+) distinct states found", out),
        "depth": number(r"depth of the complete state graph search is (\d+)", out),
        "seconds": seconds,
        "log": out if outcome == "error" else "",
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--jar", required=True, help="path to tla2tools.jar")
    parser.add_argument("--out", help="write the JSON report here")
    parser.add_argument("--only", help="run only models whose config path contains this text")
    parser.add_argument("--workers", default="auto", help="TLC worker threads")
    args = parser.parse_args()

    with open(os.path.join(HERE, "models.json"), encoding="utf-8") as f:
        manifest = json.load(f)

    tlc = subprocess.run(["java", "-cp", args.jar, "tlc2.TLC", "-help"], capture_output=True, text=True)
    version = re.search(r"TLC2 Version ([^\n]*)", tlc.stdout + tlc.stderr)

    results = []
    for model in manifest["models"]:
        if args.only and args.only not in model["config"]:
            continue
        r = run_model(args.jar, model, args.workers)
        results.append(r)
        mark = "ok  " if r["ok"] else "FAIL"
        detail = r["violated"] or r["outcome"]
        print(f"{mark} {r['config']}: {detail} (expected {r['expect']}), "
              f"{r['distinctStates']} distinct states, depth {r['depth']}, {r['seconds']} s", flush=True)
        if r["outcome"] == "error":
            print(r["log"], file=sys.stderr)

    commit = os.environ.get("GITHUB_SHA") or git("rev-parse", "HEAD")
    repository = os.environ.get("GITHUB_REPOSITORY") or manifest["repository"]
    ref = os.environ.get("GITHUB_REF_NAME") or git("rev-parse", "--abbrev-ref", "HEAD")
    now = datetime.datetime.now(datetime.timezone.utc).replace(microsecond=0)
    runs = []
    if os.environ.get("GITHUB_RUN_ID"):
        server = os.environ.get("GITHUB_SERVER_URL", "https://github.com")
        runs.append(f"{server}/{repository}/actions/runs/{os.environ['GITHUB_RUN_ID']}")

    report = {
        "schema": 1,
        "kind": "verification",
        "id": f"{now:%Y-%m-%d}-verify-{repository.split('/')[-1]}-{commit[:7]}",
        "title": f"Model checking of {repository.split('/')[-1]}",
        "version": ref,
        "repository": repository,
        "commit": commit,
        "date": now.isoformat().replace("+00:00", "Z"),
        "runs": runs,
        "notes": f"TLC {version.group(1) if version else 'unknown'}; specifications in verification/tla.",
        "suites": [
            {
                "name": f"TLC {r['config']}",
                "status": "passed" if r["ok"] else "failed",
                "passed": 1 if r["ok"] else 0,
                "failed": 0 if r["ok"] else 1,
                "unit": "models",
                "notes": f"expected {r['expect']}, got {r['violated'] or r['outcome']}; "
                         f"{r['distinctStates']} distinct states, depth {r['depth']}",
            }
            for r in results
        ],
        "scenarios": [],
        "coverage": {"percent": None},
        "verification": [{k: v for k, v in r.items() if k not in ("ok", "log")} for r in results],
    }

    if args.out:
        with open(args.out, "w", encoding="utf-8") as f:
            json.dump(report, f, indent=2)
            f.write("\n")

    return 0 if results and all(r["ok"] for r in results) else 1


if __name__ == "__main__":
    sys.exit(main())
