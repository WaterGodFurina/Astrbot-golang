#!/usr/bin/env python3
"""Merge Go-only i18n keys into the upstream dashboard locale files.

The upstream (official AstrBot) locale JSONs are the base; this adds only the
keys that exist in the Go dashboard but are missing upstream (SleepPanel,
python-shared/python-grpc runtime, goInstall, 4GB upload, etc.). Existing
upstream values always win.

Usage: apply-i18n.py <dashboard-dir> <overlay-json>
"""
import json
import os
import sys


def merge_missing(dst, src):
    added = 0
    for k, v in src.items():
        if k not in dst:
            dst[k] = v
            added += 1
        elif isinstance(dst[k], dict) and isinstance(v, dict):
            added += merge_missing(dst[k], v)
    return added


def main():
    if len(sys.argv) != 3:
        print("usage: apply-i18n.py <dashboard-dir> <overlay-json>", file=sys.stderr)
        return 2
    dash, overlay_path = sys.argv[1], sys.argv[2]
    overlay = json.load(open(overlay_path, encoding="utf-8"))
    total = 0
    locale_root = os.path.join(dash, "src", "i18n", "locales")
    for rel, partial in overlay.items():
        target = os.path.join(locale_root, rel)
        if not os.path.isfile(target):
            print(f"skip missing locale file: {rel}", file=sys.stderr)
            continue
        raw = open(target, "rb").read()
        bom = raw.startswith(b"\xef\xbb\xbf")
        data = json.loads(raw.decode("utf-8-sig"))
        n = merge_missing(data, partial)
        if not n:
            continue
        text = json.dumps(data, ensure_ascii=False, indent=2) + "\n"
        out = text.encode("utf-8")
        if bom:
            out = b"\xef\xbb\xbf" + out
        open(target, "wb").write(out)
        total += n
    print(f"i18n: merged {total} Go-only key(s) into {len(overlay)} locale file(s)")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
