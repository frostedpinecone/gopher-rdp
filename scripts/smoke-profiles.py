#!/usr/bin/env python3
"""Check both loopback launchers with disposable profiles via just smoke-profiles."""

import argparse
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

SCRIPTS = Path(__file__).resolve().parent

# Keep the client's PID for the window and shutdown checks. Record only the
# working directory, never the arguments (the NLA test supplies a password).
PROBE = """#!/bin/sh
set -eu
dir=$(dirname "$0")
pwd -P >>"$dir/launches"
exec "$dir/client" "$@"
"""


def check(root, client, form, location):
    caller = root / "caller"
    exe = root / "executable"
    caller.mkdir()
    exe.mkdir()
    # A symlink would leave the CLI looking beside the original executable.
    shutil.copy(client, exe / "client")
    probe = exe / "launch"
    probe.write_text(PROBE)
    probe.chmod(0o700)

    log = root / "existing.log"
    log.write_bytes(b"preserve")
    (root / location / "gopher-rdp.conf").write_text(f"log\nlog-file {log}\n")
    out = caller / "smoke output"
    out.mkdir()
    if form:
        command = [sys.executable, "-B", SCRIPTS / "gui-form-smoke.py",
                   "--out", out.name, "--client", "../executable/launch"]
    else:
        command = [SCRIPTS / "nla-shadow-check.sh", "--out", out.name, "../executable/launch"]
    # Interrupt the launcher first so its cleanup can stop the private displays.
    result = subprocess.run(["timeout", "-s", "INT", "-k", "30s", "120s", *command],
                            cwd=caller, capture_output=True, text=True)
    if result.returncode:
        saved = Path(tempfile.mkdtemp(prefix="smoke-profiles-")) / "output"
        shutil.move(out, saved)
        print((result.stdout + result.stderr).replace(str(out), str(saved)), file=sys.stderr)
        print(f"Launcher exited {result.returncode}. Logs saved in {saved}", file=sys.stderr)
    launches = exe / "launches"
    directories = launches.read_text().splitlines() if launches.exists() else []
    if len(directories) != (1 if form else 2):
        return f"unexpected client launches ({len(directories)})"
    if log.read_bytes() != b"preserve":
        return "the client changed the profile's log"
    if str(caller) in directories:
        return "the client ran in the caller's directory"
    if result.returncode:
        return "smoke test failed"
    return None


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("gui", type=Path, help="desktop client")
    parser.add_argument("web", type=Path, help="web client")
    args = parser.parse_args()
    failed = False
    for name, client in (("form", args.gui), ("nla", args.web)):
        for location in ("caller", "executable"):
            with tempfile.TemporaryDirectory(dir=client.parent, prefix="smoke-profiles-") as tmp:
                error = check(Path(tmp).resolve(), client, name == "form", location)
            if error:
                print(f"FAIL {name}/{location}: {error}", file=sys.stderr)
                failed = True
            else:
                print(f"PASS {name}/{location}", flush=True)
    return int(failed)


if __name__ == "__main__":
    sys.exit(main())
