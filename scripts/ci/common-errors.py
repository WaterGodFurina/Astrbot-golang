#!/usr/bin/env python3
"""Common-error gate for multi-OS CI logs.

Each immediate subdirectory under the given roots is treated as one system
(artifact name). Error-looking lines are normalized (timestamps, durations,
PIDs, hex addresses, OS paths, goroutine ids, Go line numbers) into signatures.
A signature is "common" only if it appears in every system. The common set is
written to --out; an empty file means the gate passes.

Usage:
  common-errors.py --out common.log <root> [<root> ...]

Exit status: 0 if the common error set is empty, 1 if non-empty, 2 on usage.
"""
import argparse
import os
import re
import sys

ANSI = re.compile(r"\x1b\[[0-9;]*[A-Za-z]")
TS = re.compile(r"\d{4}[-/]\d{2}[-/]\d{2}[ T]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?")
DUR = re.compile(r"\b\d+(?:\.\d+)?\s?(?:ns|µs|us|ms|s|m|h)\b")
HEX = re.compile(r"\b0x[0-9a-fA-F]+\b")
GOROUTINE = re.compile(r"goroutine \d+")
PID = re.compile(r"\b(?:pid|PID|process)\s*[=: ]\s*\d+")
WINPATH = re.compile(r"[A-Za-z]:\\[^\s:\"']+")
UNIXPATH = re.compile(r"/(?:home|tmp|Users|runner|workspace|builds|opt|var)/[^\s:\"']+")
GOLINE = re.compile(r"\.go:\d+")
SRCLINE = re.compile(r":\d+(?::\d+)?\b")
SPACES = re.compile(r"\s+")

# Lines that look like errors. Keep this reasonably specific to avoid matching
# benign counters such as "0 errors" / "error: 0".
ERR = re.compile(
    r"(?i)(\berror\b|\bfail(?:ed|ure)?\b|\bpanic\b|\bfatal\b|exception|"
    r"traceback|undefined:|cannot find|no such file|segmentation fault|"
    r"data race|timeout|timed out)"
)
# Only drop explicit "0 errors" summaries; the negative lookbehind prevents
# matching the tail of a timestamp such as "10:00:00 ERROR ...".
BENIGN = re.compile(
    r"(?i)(?<![0-9])\b0\s+errors?\b|errors?\s*[:=]\s*0\b|\bno errors?\b|\berror rate\b"
)


def normalize(line: str) -> str:
    line = ANSI.sub("", line)
    line = TS.sub("", line)
    line = DUR.sub("<dur>", line)
    line = HEX.sub("<hex>", line)
    line = GOROUTINE.sub("goroutine <n>", line)
    line = PID.sub("<pid>", line)
    line = WINPATH.sub("<path>", line)
    line = UNIXPATH.sub("<path>", line)
    line = GOLINE.sub(".go:<line>", line)
    line = SRCLINE.sub(":<line>", line)
    line = SPACES.sub(" ", line).strip()
    return line


def system_dirs(root: str):
    root = os.path.abspath(root)
    if not os.path.isdir(root):
        return []
    out = []
    for name in sorted(os.listdir(root)):
        p = os.path.join(root, name)
        if os.path.isdir(p):
            out.append((name, p))
    return out


def signatures_for(path: str):
    sigs = {}
    for dirpath, _dirs, files in os.walk(path):
        for f in files:
            fp = os.path.join(dirpath, f)
            try:
                with open(fp, "r", encoding="utf-8", errors="replace") as fh:
                    for raw in fh:
                        if not ERR.search(raw) or BENIGN.search(raw):
                            continue
                        sig = normalize(raw)
                        if sig and sig not in sigs:
                            sigs[sig] = raw.rstrip("\n")
            except OSError:
                continue
    return sigs


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", required=True)
    ap.add_argument("roots", nargs="+")
    args = ap.parse_args()

    systems = {}
    for root in args.roots:
        for name, path in system_dirs(root):
            # Keep systems even with zero errors: intersection with an empty set
            # must be empty (an error is common only if every system has it).
            systems[name] = signatures_for(path)

    if len(systems) < 2:
        print(
            f"warning: only {len(systems)} system log set(s) found; cannot compute common errors",
            file=sys.stderr,
        )
        open(args.out, "w").close()
        return 0

    names = sorted(systems)
    sets = [set(systems[n]) for n in names]
    union = set().union(*sets)
    common = set.intersection(*sets)
    jaccard = (len(common) / len(union)) if union else 0.0
    print(f"systems: {', '.join(names)}")
    print(f"error signatures: {[len(s) for s in sets]} union={len(union)} common={len(common)} jaccard={jaccard:.3f}")

    with open(args.out, "w", encoding="utf-8") as fh:
        if common:
            fh.write("# common errors present in every system\n")
            for sig in sorted(common):
                # Prefer the raw line from the first system, plus signature.
                raw = systems[names[0]][sig]
                fh.write(f"{raw}\n  signature: {sig}\n")
    size = os.path.getsize(args.out)
    print(f"common error log: {args.out} ({size} bytes)")
    return 0 if size == 0 else 1


if __name__ == "__main__":
    raise SystemExit(main())
