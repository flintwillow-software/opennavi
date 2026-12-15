#!/usr/bin/env python3
"""Render a TUI binary in a real pty and print the resulting screen.

This is the preview loop for presentation work: it runs a navi in a
pseudo-terminal at a fixed size, captures what it draws, and strips the escape
sequences so the frame can be read (and diffed) in a normal terminal.

  ./scripts/pty-preview.py 120 36 -- ./var/bin/navi-standard run

It is a development tool, not a test: the goldens (and teatest, once adopted)
are the contract. This exists so a layout change can be LOOKED AT without
standing up a daemon and attaching over the gateway.
"""
import fcntl
import os
import pty
import re
import select
import struct
import sys
import termios
import time


def main() -> int:
    args = sys.argv[1:]
    if "--" not in args:
        sys.exit(__doc__)
    split = args.index("--")
    cols, rows = (int(x) for x in args[:split])
    cmd = args[split + 1 :]
    seconds = float(os.environ.get("PREVIEW_SECONDS", "10"))

    pid, fd = pty.fork()
    if pid == 0:
        os.environ["TERM"] = "xterm-256color"
        os.execvp(cmd[0], cmd)

    fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, 0, 0))

    buf = b""
    deadline = time.time() + seconds
    while time.time() < deadline:
        ready, _, _ = select.select([fd], [], [], 0.3)
        if not ready:
            continue
        try:
            data = os.read(fd, 65536)
        except OSError:
            break
        if not data:
            break
        buf += data

    try:
        os.kill(pid, 9)
    except ProcessLookupError:
        pass

    text = buf.decode("utf-8", "replace")
    text = re.sub(r"\x1b\][^\x07\x1b]*(\x07|\x1b\\)", "", text)  # OSC
    text = re.sub(r"\x1b\[[0-9;?]*[a-zA-Z]", "", text)  # CSI
    text = re.sub(r"\x1b[()][A-Za-z0-9]", "", text)  # charset
    print(text)
    return 0


if __name__ == "__main__":
    sys.exit(main())
