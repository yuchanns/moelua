"""Exercise the built CLI through a real POSIX pseudo-terminal."""

import fcntl
import os
import pty
import re
import select
import signal
import struct
import subprocess
import sys
import termios
import time


ANSI = re.compile(rb"\x1b\[[0-?]*[ -/]*[@-~]")


class Session:
    def __init__(self, binary, args):
        self.master, self.slave = pty.openpty()
        fcntl.ioctl(self.slave, termios.TIOCSWINSZ, struct.pack("HHHH", 24, 80, 0, 0))
        self.original = termios.tcgetattr(self.slave)
        self.buffer = b""
        self.transcript = b""

        def terminal_session():
            os.setsid()
            fcntl.ioctl(0, termios.TIOCSCTTY, 0)

        self.status_read, status_write = os.pipe()
        # Keep a separate session leader alive until the restoration assertion.
        # macOS revokes a controlling PTY when its session leader exits.
        self.process = subprocess.Popen(
            [sys.executable, __file__, "--session-worker", str(status_write), binary, "-E", *args],
            stdin=self.slave,
            stdout=self.slave,
            stderr=self.slave,
            preexec_fn=terminal_session,
            pass_fds=(status_write,),
            env={**os.environ, "TERM": "xterm-256color"},
        )
        os.close(status_write)

    def send(self, text):
        os.write(self.master, text.encode())

    def expect(self, pattern):
        deadline = time.monotonic() + 10
        while True:
            plain = ANSI.sub(b"", self.buffer)
            if re.search(pattern, plain, re.S):
                self.buffer = b""
                return
            if time.monotonic() >= deadline:
                raise AssertionError(f"missing {pattern!r}\n{self.transcript!r}")
            ready, _, _ = select.select([self.master], [], [], 0.1)
            if ready:
                data = os.read(self.master, 65536)
                self.buffer += data
                self.transcript += data

    def result(self, text):
        self.expect(rb"[\r\n]" + re.escape(text.encode()) + rb"\r?\n.*> ")

    def wait_exit(self):
        # Keep draining the terminal while the child restores it and exits.
        # In particular, macOS can wait for pending PTY output to be consumed.
        deadline = time.monotonic() + 5
        while True:
            if time.monotonic() >= deadline:
                raise AssertionError(f"CLI did not exit\n{self.transcript!r}")
            ready, _, _ = select.select([self.master, self.status_read], [], [], 0.05)
            if self.master in ready:
                self.transcript += os.read(self.master, 65536)
            if self.status_read in ready:
                return int(os.read(self.status_read, 32))

    def close(self):
        if self.process.poll() is None:
            os.killpg(self.process.pid, signal.SIGKILL)
        os.close(self.master)
        os.close(self.slave)
        os.close(self.status_read)
        self.process.wait(timeout=5)


def check(binary, args):
    session = Session(binary, args)
    try:
        session.expect(rb"> ")
        # Left/right, delete and insertion change the expression that is executed.
        session.send("10+3\x1b[D\x1b[D\x1b[C\x1b[3~2\r")
        session.result("12")
        # Down returns to the in-progress line after browsing history with Up.
        session.send("6*8\x1b[A\x1b[B\r")
        session.result("48")
        session.send("\x1b[A\r")
        session.result("48")
        # Edit a full-width character in a UTF-8 string.
        session.send('print("中又")\x1b[D\x1b[D\x1b[D\x1b[3~文\x05\r')
        session.result("中文")
        session.send("function double(x)\r")
        session.expect(rb">> ")
        session.send("return x * 2\r")
        session.expect(rb">> ")
        session.send("end\r")
        session.expect(rb"> ")
        session.send("double(21)\r")
        session.result("42")
        # One write includes input for both the editor and Lua's shared io.stdin.
        session.send('print("READ", io.read())\rshared-input\n')
        session.result("READ\tshared-input")
        # Cancel an incomplete block without executing its accumulated source.
        session.send("function unfinished()\r")
        session.expect(rb">> ")
        session.send("\x03")
        session.expect(rb"> ")
        session.send("unfinished == nil\r")
        session.result("true")
        # During Lua execution, normal terminal SIGINT interrupts the running chunk.
        session.send("while true do end\r")
        time.sleep(0.1)
        session.send("\x03")
        session.expect(rb"interrupted.*> ")
        session.send("21 * 2\r")
        session.result("42")
        session.send("\x04")
        assert session.wait_exit() == 0
        restored = termios.tcgetattr(session.slave)
        expected = session.original.copy()
        if sys.platform == "darwin":
            # XNU sets PENDIN when TIOCSETA restores ICANON. It is pending-input
            # state, not a changed terminal setting (bsd/kern/tty.c).
            restored[3] &= ~termios.PENDIN
            expected[3] &= ~termios.PENDIN
        assert restored == expected, f"terminal attributes differ: before={expected!r}; after={restored!r}"
        print("PASS real PTY:", " ".join(args) or "interpreter", flush=True)
    finally:
        session.close()


def session_worker(status_fd, command):
    child = os.fork()
    if child == 0:
        os.execv(command[0], command)
    signal.signal(signal.SIGINT, signal.SIG_IGN)
    _, status = os.waitpid(child, 0)
    os.write(status_fd, str(os.waitstatus_to_exitcode(status)).encode())
    os.close(status_fd)
    signal.pause()


if __name__ == "__main__":
    if sys.argv[1] == "--session-worker":
        session_worker(int(sys.argv[2]), sys.argv[3:])
        sys.exit(0)
    binary = os.path.abspath(sys.argv[1])
    check(binary, [])
    check(binary, ["-jit"])
