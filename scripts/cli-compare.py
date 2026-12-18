#!/usr/bin/env python3
# File:          cli-compare.py
# Repository:    gopher-rdp
# Path:          scripts/cli-compare.py
# Last changed:  2026-12-18
# Summary:       Compare two gopher-rdp builds' command-line behaviour.
#
# Description:
#   Runs two gopher-rdp executables through the same matrix of command lines and
#   reports every case whose exit status, standard output, standard error or created
#   files differ. Each run gets a fresh working directory, a copy of the executable in
#   its own directory (so no gopher-rdp.conf beside a build is read), a scratch HOME
#   and XDG directories, and no session bus or display. Cases that connect use the
#   closed port 127.0.0.1:1, so no network traffic leaves the host; every run still
#   starts the profiling server on localhost:6060. Timestamps and directory names are
#   normalized before comparing. Needs python3; the builds should be made without the
#   gui tag, since GUI cases expect the "requires a build with GUI support" error.
#
# Usage:         python3 -B scripts/cli-compare.py OLD NEW [--case NAME]...

import argparse
import os
import re
import shutil
import subprocess
import sys
import tempfile

GOOD_CONF = "host 127.0.0.1\nport 1\nuser carol\npass secret\n"
LOCAL = ["-host", "127.0.0.1", "-port", "1"]

# name, arguments, files to create in the working directory
CASES = [
    ("version", ["-version"], {}),
    ("help", ["-help"], {}),
    ("no arguments", [], {}),
    ("missing host", ["-user", "alice"], {}),
    ("connect refused", LOCAL + ["-user", "alice", "-pass", "x"], {}),
    ("default user", LOCAL, {}),
    ("bad keyboard", LOCAL + ["-keyboard", "qwerty"], {}),
    ("unicode keyboard", LOCAL + ["-keyboard", "Unicode"], {}),
    ("display without viewer", ["-host", "h.example", "-display", "2"], {}),
    ("audio input with gui", ["-host", "h.example", "-gui", "-audio-in"], {}),
    ("gui unavailable", ["-host", "h.example", "-gui", "1920x1080"], {}),
    ("form unavailable", ["-gui"], {}),
    ("missing config", ["-config", "missing.conf"], {}),
    ("config", ["-config", "good.conf"], {"good.conf": GOOD_CONF}),
    ("config with override", ["-config", "good.conf", "-user", "dave"], {"good.conf": GOOD_CONF}),
    ("config with equals", ["-config=good.conf"], {"good.conf": GOOD_CONF}),
    ("config in working directory", [], {"gopher-rdp.conf": GOOD_CONF}),
    ("bad config value", ["-config", "bad.conf"], {"bad.conf": "host 127.0.0.1\nadmin maybe\n"}),
    ("unknown flag", ["-nope"], {}),
    ("bad display", ["-display", "0", "-host", "h.example"], {}),
    ("bad printer", ["-printer", "bad", "-host", "h.example"], {}),
    ("bad usb", ["-usb", "xyz", "-host", "h.example"], {}),
    ("log to stderr", ["-log", "-log-level", "debug"] + LOCAL, {}),
    ("log components", ["-log", "NLA,X224", "-log-level", "debug"] + LOCAL, {}),
    ("log file", ["-log", "-log-file"] + LOCAL, {}),
    ("named log file", ["-log", "-log-file", "s.log"] + LOCAL, {}),
    ("log file in missing directory", ["-log", "-log-file=nodir/s.log"] + LOCAL, {}),
    ("cpu profile in missing directory", ["-cpu-profile", "nodir/x.prof", "-host", "h.example"], {}),
    ("cpu profile on early exit", ["-cpu-profile", "cpu.prof", "-user", "alice"], {}),
    ("memory profile on connect failure", ["-mem-profile", "mem.prof"] + LOCAL, {}),
    ("depth past 16 bits", LOCAL + ["-depth", "65568"], {}),
    ("negative desktop scale", LOCAL + ["-desktop-scale", "-1"], {}),
    ("negative device scale", LOCAL + ["-device-scale", "-1"], {}),
    ("negative audio rate", LOCAL + ["-audio-out=-5"], {}),
    ("audio rate past 32 bits", LOCAL + ["-audio-out=4294967297"], {}),
    ("visual flags", LOCAL + ["-disable-visuals", "-wallpaper=true", "-smartcard", "-audio-out", "remote"], {}),
]

TIME = re.compile(r"\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}")


def run_case(exe, args, files, root):
    """Runs exe with args in a fresh directory and returns its normalized result."""
    work = tempfile.mkdtemp(dir=root)
    exe_dir = tempfile.mkdtemp(dir=root)
    home = tempfile.mkdtemp(dir=root)
    exe_copy = os.path.join(exe_dir, "gopher-rdp")
    shutil.copy2(exe, exe_copy)
    for name, text in files.items():
        with open(os.path.join(work, name), "w", encoding="utf-8") as f:
            f.write(text)
    env = {k: v for k, v in os.environ.items() if not k.startswith(("XDG_", "WAYLAND", "GOPHER_RDP"))}
    env.pop("DISPLAY", None)
    env.update(HOME=home, XDG_CONFIG_HOME=os.path.join(home, ".config"),
               XDG_CACHE_HOME=os.path.join(home, ".cache"), XDG_RUNTIME_DIR=tempfile.mkdtemp(dir=root),
               DBUS_SESSION_BUS_ADDRESS="unix:path=/dev/null")
    try:
        p = subprocess.run([exe_copy] + args, cwd=work, env=env, capture_output=True, timeout=20, check=False)
        code, out, err = p.returncode, p.stdout, p.stderr
    except subprocess.TimeoutExpired as e:
        code, out, err = "timeout", e.stdout or b"", e.stderr or b""
    created = []
    for name in sorted(os.listdir(work)):
        if name in files:
            continue
        path = os.path.join(work, name)
        size = os.path.getsize(path) if os.path.isfile(path) else -1
        created.append(f"{name}: {'empty' if size == 0 else 'non-empty' if size > 0 else 'directory'}")

    def norm(b):
        text = b.decode("utf-8", "replace")
        for d, label in ((work, "<work>"), (exe_dir, "<exe>"), (home, "<home>")):
            text = text.replace(d, label)
        return TIME.sub("<time>", text)

    return [f"exit: {code}", "stdout:", norm(out), "stderr:", norm(err), "files:"] + created


def main():
    ap = argparse.ArgumentParser(description="Compare two gopher-rdp builds' command-line behaviour. "
                                 "Exit status: 0 when every case matches, 1 when one differs, 2 for usage errors.")
    ap.add_argument("old", help="the reference gopher-rdp executable")
    ap.add_argument("new", help="the gopher-rdp executable to compare")
    ap.add_argument("--case", action="append", default=[], help="run only this case (repeatable)")
    a = ap.parse_args()
    names = [c[0] for c in CASES]
    unknown = [n for n in a.case if n not in names]
    if unknown:
        ap.error(f"unknown cases: {unknown}; cases: {names}")
    cases = [c for c in CASES if not a.case or c[0] in a.case]
    differ = 0
    with tempfile.TemporaryDirectory(prefix="cli-compare-") as root:
        for name, args, files in cases:
            old = run_case(os.path.abspath(a.old), args, files, root)
            new = run_case(os.path.abspath(a.new), args, files, root)
            if old == new:
                print(f"SAME    {name}")
                continue
            differ += 1
            print(f"DIFFERS {name}: {' '.join(args)}")
            import difflib
            for line in difflib.unified_diff("\n".join(old).splitlines(), "\n".join(new).splitlines(),
                                             "old", "new", lineterm="", n=1):
                print("    " + line)
    print(f"{len(cases) - differ}/{len(cases)} cases match")
    return 1 if differ else 0


if __name__ == "__main__":
    sys.exit(main())
