#!/usr/bin/env python3
"""Smoke-test the desktop viewer's connection form against a local RDP server.

Starts two private Xvfb displays. On the first, FreeRDP's shadow server listens on
127.0.0.1 without sign-in (/sec:tls -auth). On the second, the GUI client starts with
-gui and no host, so it shows the connection form. The script types a closed loopback
port and checks that the form shows an error, then types the shadow server's port and
checks that the client connects and the window turns from the form into the session.
Screenshots of each step go to OUTDIR. Nothing connects beyond 127.0.0.1, and the
client and server run with a temporary HOME.

The shadow server does not send gopher-rdp any frames (a gap that predates the form),
so the script does not check what the session draws.

Requires: Xvfb, xdotool, ImageMagick (import, magick) and freerdp-shadow-cli3, plus a
GUI build of the client:

  go build -tags gui -o bin/linux-amd64/gopher-rdp ./client

Run from the repository root:

  python3 -B scripts/gui-form-smoke.py --out DIR [--client PATH]

Exit status: 0 when every step passed, 1 when a step failed, 2 for invalid usage.
"""

import argparse
import os
import random
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time
from pathlib import Path

ERROR_COLOUR = "#da4453"  # formError in display/gui/formdraw.go
PANEL_COLOUR = "#292c30"  # formPanel in display/gui/formdraw.go
FORM_TITLE = "Connect - gopher-rdp"
SESSION_TITLE = "gopher-rdp"
HOLD = 0.05  # seconds a key or button stays down; the window polls at 60 Hz
TOOLS = ["Xvfb", "xdotool", "import", "magick", "freerdp-shadow-cli3"]


class StepFailed(Exception):
    """A smoke-test step did not reach its expected state."""


def arguments():
    parser = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--out", type=Path, required=True,
                        help="existing directory for screenshots and logs")
    parser.add_argument("--client", type=Path,
                        default=Path("bin/linux-amd64/gopher-rdp"),
                        help="GUI build of the client (default: %(default)s)")
    args = parser.parse_args()
    if not args.out.is_dir():
        parser.error(f"--out must be an existing directory: {args.out}")
    if not os.access(args.client, os.X_OK):
        parser.error(f"--client is not an executable: {args.client}")
    missing = [t for t in TOOLS if shutil.which(t) is None]
    if missing:
        parser.error("missing required tools: " + ", ".join(missing))
    return args


class Session:
    """Owns the processes the smoke test starts and stops them."""

    def __init__(self, out, home):
        self.out = out
        self.home = home
        self.procs = []

    def start(self, name, cmd, env):
        log = open(self.out / f"{name}.log", "w")
        proc = subprocess.Popen(cmd, env=env, stdout=log, stderr=subprocess.STDOUT,
                                stdin=subprocess.DEVNULL, start_new_session=True)
        log.close()
        self.procs.append((name, proc))
        return proc

    def xvfb(self, name):
        # Abstract X sockets are shared by every session in the network
        # namespace, and X clients try them first, so Xvfb's own choice of
        # the lowest free number can collide with another session's server.
        # Use a random high number that no one is listening on instead.
        for _ in range(20):
            number = random.randint(200, 899)
            if x_listening(number):
                continue
            proc = subprocess.Popen(
                ["Xvfb", f":{number}", "-screen", "0", "1280x800x24", "-nolisten", "tcp"],
                stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL, start_new_session=True)
            deadline = time.monotonic() + 5
            while proc.poll() is None and not x_listening(number):
                if time.monotonic() > deadline:
                    break
                time.sleep(0.05)
            if proc.poll() is None and x_listening(number):
                self.procs.append((name, proc))
                return f":{number}"
            if proc.poll() is None:
                proc.kill()
            proc.wait()
        raise StepFailed(f"{name}: could not start Xvfb on a free display")

    def stop(self):
        for name, proc in reversed(self.procs):
            if proc.poll() is None:
                os.killpg(proc.pid, signal.SIGTERM)
                try:
                    proc.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    os.killpg(proc.pid, signal.SIGKILL)
                    proc.wait()
            print(f"stopped {name} (exit {proc.returncode})")


def environment(home, display):
    runtime = home / f"runtime{display.strip(':')}"
    runtime.mkdir(mode=0o700, exist_ok=True)
    return {
        "PATH": "/usr/bin:/usr/sbin:/bin:/sbin", "LANG": "C.UTF-8",
        "HOME": str(home), "XDG_CONFIG_HOME": str(home / "config"),
        "XDG_CACHE_HOME": str(home / "cache"), "XDG_RUNTIME_DIR": str(runtime),
        "DBUS_SESSION_BUS_ADDRESS": "unix:path=/dev/null", "DISPLAY": display,
    }


def x_listening(number):
    with socket.socket(socket.AF_UNIX) as s:
        try:
            s.connect(f"\0/tmp/.X11-unix/X{number}")
        except OSError:
            return False
        return True


def xdotool(env, *args):
    result = subprocess.run(["xdotool", *args], env=env, capture_output=True,
                            text=True, timeout=10)
    if result.returncode != 0:
        raise StepFailed(f"xdotool {' '.join(args)}: {result.stderr.strip()}")
    return result.stdout.strip()


def wait_until(what, check, timeout=15.0):
    deadline = time.monotonic() + timeout
    while True:
        value = check()
        if value:
            return value
        if time.monotonic() > deadline:
            raise StepFailed(f"timed out waiting for {what}")
        time.sleep(0.1)


def find_window(env, pid, title):
    def search():
        result = subprocess.run(
            ["xdotool", "search", "--all", "--pid", str(pid), "--name", f"^{title}$"],
            env=env, capture_output=True, text=True, timeout=10)
        ids = result.stdout.split()
        return ids[0] if len(ids) == 1 else None
    return wait_until(f"a window titled {title!r}", search)


def capture(env, window, path):
    subprocess.run(["import", "-window", window, str(path)], env=env, check=True,
                   timeout=10)
    histogram = subprocess.run(["magick", str(path), "-format", "%c", "histogram:info:"],
                               capture_output=True, text=True, check=True, timeout=30)
    return histogram.stdout.lower()


def tap_key(env, key):
    xdotool(env, "keydown", key)
    time.sleep(HOLD)
    xdotool(env, "keyup", key)
    time.sleep(HOLD)


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def listening(port):
    with socket.socket() as s:
        s.settimeout(0.2)
        return s.connect_ex(("127.0.0.1", port)) == 0


def replace_computer(env, text):
    tap_key(env, "End")
    for _ in range(40):
        tap_key(env, "BackSpace")
    xdotool(env, "type", "--delay", "20", text)


def run(args, session, home):
    server_display = session.xvfb("server-xvfb")
    client_display = session.xvfb("client-xvfb")
    server_env = environment(home, server_display)
    client_env = environment(home, client_display)

    port = free_port()
    session.start("shadow", ["freerdp-shadow-cli3", "/bind-address:127.0.0.1",
                             f"/port:{port}", "/sec:tls", "-auth"], server_env)
    wait_until(f"the shadow server on port {port}", lambda: listening(port))
    print(f"shadow server listening on 127.0.0.1:{port}")

    client = session.start("client", [str(args.client.resolve()), "-gui", "960x600"],
                           client_env)
    window = find_window(client_env, client.pid, FORM_TITLE)
    wait_until("the form to be drawn",
               lambda: PANEL_COLOUR in capture(client_env, window, args.out / "1-form.png"))
    print("form shown")

    xdotool(client_env, "windowfocus", "--sync", window)
    if xdotool(client_env, "getwindowfocus") != window:
        raise StepFailed("the form window did not get the input focus")
    closed = free_port()
    xdotool(client_env, "type", "--delay", "20", f"127.0.0.1:{closed}")
    tap_key(client_env, "Return")
    wait_until("the connection error",
               lambda: ERROR_COLOUR in capture(client_env, window, args.out / "2-error.png"))
    print(f"error shown for closed port {closed}")

    replace_computer(client_env, f"127.0.0.1:{port}")
    tap_key(client_env, "Return")
    wait_until("the session window title",
               lambda: xdotool(client_env, "getwindowname", window) == SESSION_TITLE,
               timeout=30)
    wait_until("the client's Connected message",
               lambda: "] Connected" in (args.out / "client.log").read_text())
    wait_until("the form to leave the window",
               lambda: PANEL_COLOUR not in capture(client_env, window,
                                                   args.out / "3-session.png"))
    print("the window turned into the session")
    if client.poll() is not None:
        raise StepFailed(f"the client exited with status {client.returncode}")


def main():
    args = arguments()
    with tempfile.TemporaryDirectory(prefix="gui-form-smoke-") as tmp:
        session = Session(args.out, Path(tmp))
        try:
            run(args, session, Path(tmp))
        except (StepFailed, subprocess.SubprocessError, OSError) as err:
            print(f"FAILED: {err}", file=sys.stderr)
            return 1
        finally:
            session.stop()
    print(f"PASSED; screenshots and logs are in {args.out}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
