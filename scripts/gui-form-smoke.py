#!/usr/bin/env python3
"""Smoke-test the desktop viewer's connection form against a local RDP server.

Starts two private Xvfb displays. On the first, FreeRDP's shadow server listens on
127.0.0.1 without sign-in (/sec:tls -auth). On the second, the GUI client starts with
-gui and no host, so it shows the connection form. The script types a closed loopback
port and checks that the form shows an error, then types the shadow server's port and
checks that the client connects, the window turns from the form into the session, and
the session shows the server's screen, which has one colour.
Screenshots of each step go to OUTDIR. Nothing connects beyond 127.0.0.1, and the
client and server run in a temporary HOME. The client gets an empty profile so it
ignores gopher-rdp.conf beside the executable and in the caller's directory.

The server's display is 1280x1024 because FreeRDP 3.33.1's shadow server fails to
capture some other sizes, such as 1280x800, and then sends no picture to any client.

Requires: Xvfb, xsetroot, xdotool, ImageMagick (import, magick) and
freerdp-shadow-cli3, plus a GUI build of the client:

  go build -tags gui -o bin/linux-amd64/gopher-rdp ./client

Run from the repository root:

  python3 -B scripts/gui-form-smoke.py --out DIR [--client PATH]

Exit status: 0 when every step passed, 1 when a step failed, 2 for invalid usage.
"""

import argparse
import os
import re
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
SCREEN_COLOUR = (48, 96, 192)  # of the server's screen
FORM_TITLE = "Connect - gopher-rdp"
SESSION_TITLE = "gopher-rdp"
HOLD = 0.05  # seconds a key or button stays down; the window polls at 60 Hz
TOOLS = ["Xvfb", "xsetroot", "xdotool", "import", "magick", "freerdp-shadow-cli3"]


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
        proc = subprocess.Popen(cmd, cwd=self.home, env=env, stdout=log, stderr=subprocess.STDOUT,
                                stdin=subprocess.DEVNULL, start_new_session=True)
        log.close()
        self.procs.append((name, proc))
        return proc

    def xvfb(self, name):
        # Let Xvfb choose the display (-displayfd): it skips any number whose
        # sockets it cannot all create, including the abstract socket every
        # session shares, and writes the number once it listens. With -noreset
        # it keeps the screen's colour after xsetroot has disconnected.
        read_fd, write_fd = os.pipe()
        proc = subprocess.Popen(
            ["Xvfb", "-displayfd", str(write_fd), "-screen", "0", "1280x1024x24",
             "-nolisten", "tcp", "-noreset"],
            pass_fds=[write_fd], stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, start_new_session=True)
        os.close(write_fd)
        self.procs.append((name, proc))
        with os.fdopen(read_fd) as f:
            number = f.readline().strip()
        if not number or proc.poll() is not None:
            raise StepFailed(f"{name}: Xvfb did not start")
        return ":" + number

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


def shows_screen(histogram):
    """Report whether most pixels have the server's colour, or nearly so after decoding."""
    near = total = 0
    for line in histogram.splitlines():
        # Such as "  576000: (48,96,192) #3060c0 srgb(48,96,192)"
        match = re.match(r"\s*(\d+): \((\d+),(\d+),(\d+)", line)
        if match:
            count, *colour = map(int, match.groups())
            total += count
            if all(abs(a - b) <= 8 for a, b in zip(colour, SCREEN_COLOUR)):
                near += count
    return near > total / 2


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
    subprocess.run(["xsetroot", "-solid", "#%02x%02x%02x" % SCREEN_COLOUR], env=server_env,
                   check=True, timeout=10)
    client_env = environment(home, client_display)

    port = free_port()
    session.start("shadow", ["freerdp-shadow-cli3", "/bind-address:127.0.0.1",
                             f"/port:{port}", "/sec:tls", "-auth"], server_env)
    wait_until(f"the shadow server on port {port}", lambda: listening(port))
    print(f"shadow server listening on 127.0.0.1:{port}")

    profile = home / "empty.conf"
    profile.touch(mode=0o600, exist_ok=False)
    client = session.start("client", [str(args.client.resolve()), "-config", str(profile),
                                      "-gui", "960x600"], client_env)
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
    wait_until("the server's screen in the session",
               lambda: shows_screen(capture(client_env, window, args.out / "4-screen.png")))
    print("the session shows the server's screen")
    if client.poll() is not None:
        raise StepFailed(f"the client exited with status {client.returncode}")


def main():
    args = arguments()
    with tempfile.TemporaryDirectory(prefix="gui-form-smoke-") as tmp:
        home = Path(tmp).resolve()
        session = Session(args.out, home)
        try:
            run(args, session, home)
        except (StepFailed, subprocess.SubprocessError, OSError) as err:
            print(f"FAILED: {err}", file=sys.stderr)
            return 1
        finally:
            session.stop()
    print(f"PASSED; screenshots and logs are in {args.out}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
