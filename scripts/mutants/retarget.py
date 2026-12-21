#!/usr/bin/env python3
"""Point mutation cases at the file that now holds their text.

After code moves out of a Go file, give that file and the lists that may
name it. Each case naming the file moves to the one Go file in the same
directory whose text holds its `old` exactly once, among test files for a
moved test file and among the other files otherwise. A case whose `old`
occurs in none of them was stale before the move: it stays as it is and
is reported. Nothing is written if any case matches more than once, and
only the `file` values change. When files that kept their code repeat a
case's text, name the files the code moved into with --into.

    python3 -B scripts/mutants/retarget.py client.go scripts/mutants/*.json --into connect.go mcs.go
"""

import argparse
import json
import os
import re
import sys
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]


def sources(moved, into):
    """Read the candidate files, keyed as cases name them: the moved file and
    those listed in into, or every Go file of its kind in its directory."""
    folder = (ROOT / moved).parent
    test = moved.endswith("_test.go")
    paths = [ROOT / moved, *(ROOT / p for p in into)] if into else sorted(folder.glob("*.go"))
    return {
        p.relative_to(ROOT).as_posix(): p.read_text(encoding="utf-8")
        for p in paths
        if p.name.endswith("_test.go") == test
    }


def resolve(old, texts):
    """Return the one file holding old exactly once, "" if none holds it, or None if it is ambiguous."""
    counts = {name: text.count(old) for name, text in texts.items()}
    holders = [name for name, n in counts.items() if n]
    if not holders:
        return ""
    if len(holders) == 1 and counts[holders[0]] == 1:
        return holders[0]
    return None


def plan(path, moved, texts):
    """Return the list's new text, its targets, its stale cases and the cases that matched twice."""
    text = path.read_text(encoding="utf-8")
    cases = json.loads(text)
    if not isinstance(cases, list):
        return None, [], [], []
    mine = [c for c in cases if isinstance(c, dict) and c.get("file") == moved]
    found = [resolve(c.get("old", ""), texts) for c in mine]
    failed = [c.get("name", "?") for c, t in zip(mine, found) if t is None]
    stale = [c.get("name", "?") for c, t in zip(mine, found) if t == ""]
    targets = [t or moved for t in found]
    pattern = re.compile(r'("file"\s*:\s*)"' + re.escape(moved) + '"')
    if failed or not mine:
        return None, targets, stale, failed
    if len(pattern.findall(text)) != len(mine):
        return None, targets, stale, [f"{len(mine)} cases but a different number of file fields"]
    queue = iter(targets)
    new = pattern.sub(lambda m: m.group(1) + json.dumps(next(queue)), text)
    for case, target in zip(mine, targets):
        case["file"] = target
    if json.loads(new) != cases:
        return None, targets, stale, ["the rewritten list does not parse back to the same cases"]
    return new, targets, stale, []


def write(path, text):
    """Replace the list through a temporary file in the same directory."""
    mode = path.stat().st_mode
    fd, tmp = tempfile.mkstemp(dir=path.parent, prefix=path.name + ".")
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            f.write(text)
        os.chmod(tmp, mode)
        os.replace(tmp, path)
    except BaseException:
        os.unlink(tmp)
        raise


def main():
    parser = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    parser.add_argument("moved", help="the file code moved out of, as cases name it (relative to the repository)")
    parser.add_argument("lists", nargs="+", type=Path, help="mutation lists to update")
    parser.add_argument("--dry-run", action="store_true", help="report the new targets without writing")
    parser.add_argument("--into", nargs="+", default=[], metavar="FILE",
                        help="only the files the code moved into, when other files repeat its text")
    args = parser.parse_args()
    texts = sources(args.moved, args.into)
    if args.moved not in texts:
        sys.exit(f"{args.moved}: no such Go file")
    changes, failures = [], []
    for path in args.lists:
        new, targets, stale, failed = plan(path, args.moved, texts)
        failures += [f"{path}: {name}" for name in failed]
        for name in stale:
            print(f"{path}: stale before the move, left as is: {name}", file=sys.stderr)
        if new is not None and new != path.read_text(encoding="utf-8"):
            changes.append((path, new, targets))
    if failures:
        print("\n".join(failures), file=sys.stderr)
        sys.exit(f"{len(failures)} cases matched more than once; nothing written")
    for path, new, targets in changes:
        summary = ", ".join(f"{targets.count(t)} {t}" for t in sorted(set(targets)))
        print(f"{path}: {summary}")
        if not args.dry_run:
            write(path, new)


if __name__ == "__main__":
    main()
