#!/usr/bin/env python3
"""Generate duration weights from successful, uncached CI artifact downloads."""

import argparse
import json
import math
import statistics
from collections import defaultdict
from pathlib import Path

MINIMUM_SAMPLES = 3
PACKAGE = "github.com/agent-grid/agentsmith/internal/server"


def collect(directories, minimum):
    samples = defaultdict(list)
    run_ids = set()
    included_runs = []
    for directory in directories:
        run_id = int(directory.name)
        if run_id <= 0 or run_id in run_ids:
            raise ValueError(f"invalid or duplicate Actions run ID: {run_id}")
        run_ids.add(run_id)
        timings = {}
        for path in sorted(directory.glob("server-race-*-timings-*/*.json")):
            data = json.loads(path.read_text())
            if data["package"] != PACKAGE or data["outcome"] != "pass" or data["cached"]:
                continue
            for row in data["tests"]:
                if row["outcome"] != "pass":
                    continue
                name, seconds = row["test"], row["seconds"]
                if (
                    not isinstance(name, str)
                    or not name.isidentifier()
                    or not name.startswith(("Test", "Fuzz", "Example"))
                    or isinstance(seconds, bool)
                    or not isinstance(seconds, (int, float))
                    or not math.isfinite(seconds)
                    or seconds < 0
                ):
                    raise ValueError(f"invalid timing entry in Actions run {run_id}")
                if name in timings:
                    raise ValueError(f"duplicate test timing in Actions run {run_id}: {name}")
                timings[name] = seconds
        if timings:
            included_runs.append(run_id)
        for name, seconds in timings.items():
            samples[name].append(seconds)
    weights = {
        name: round(statistics.median(values) * 1000)
        for name, values in samples.items()
        if len(values) >= minimum
    }
    if not weights:
        raise ValueError(f"no tests have at least {minimum} fresh samples")
    return {
        "minimum_samples": minimum,
        "runs": sorted(included_runs),
        "weights_ms": weights,
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path)
    parser.add_argument("directories", metavar="RUN_ID_DIR", type=Path, nargs="+")
    args = parser.parse_args()
    weights = collect(args.directories, MINIMUM_SAMPLES)
    args.output.write_text(json.dumps(weights, indent=2, sort_keys=True) + "\n")


if __name__ == "__main__":
    main()
