#!/usr/bin/env python3
"""Tries a repo's checks in a fresh copy, with what is easy to copy of the job unit.

  try-checks.py FOLDER --clone ADDRESS --branch NAME [--env NAME=VALUE]... [--limit MINUTES] COMMAND...

It clones the branch into FOLDER/repo and runs each command there with sh, one after
another. When FOLDER/repo is there already, it is used as it is. Then it prints how each
command ended, how long it took, and which internet hosts were asked for.

A command that takes longer than the limit, 60 minutes unless given, is ended, and the next
one starts. What a command leaves running is ended with it, as in the job unit.

As in the job unit, the commands get none of the account's environment, a home folder that
is empty, the usual PATH, the umask 0077, and HTTPS on port 443 as the only way out. Docker
is out of reach. Unlike there, they run as this account, so they can still open its files,
and a program that ignores the proxy variables gets out unseen.
"""

import argparse
import ctypes
import os
import pathlib
import re
import select
import signal
import socket
import socketserver
import subprocess
import sys
import tempfile
import threading
import time

PATH = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
LINES = 40  # of the output of a command that failed
PR_SET_CHILD_SUBREAPER = 36

asked = {}  # what was asked for, and whether the job unit could let it through
lock = threading.Lock()


class Proxy(socketserver.StreamRequestHandler):
    """Lets HTTPS through as the proxy of cook would for a granted host, and notes the host."""

    def handle(self):
        method, _, rest = self.rfile.readline(65536).decode("latin-1").partition(" ")
        target = rest.split(" ")[0]
        while self.rfile.readline(65536) not in (b"\r\n", b"\n", b""):
            pass
        host, _, port = target.rpartition(":")
        passes = method == "CONNECT" and port == "443"
        # The path of an address can hold a password, so only the host is noted.
        name = host if passes else target if method == "CONNECT" else "http://" + re.sub(r"^\w+://([^/@]*@)?|/.*$", "", target)
        with lock:
            asked[name] = passes
        if not passes:
            self.wfile.write(b"HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n")
            return
        try:
            out = socket.create_connection((host, 443), timeout=30)
        except OSError:
            self.wfile.write(b"HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
            return
        with out:
            out.settimeout(None)
            self.wfile.write(b"HTTP/1.1 200 OK\r\n\r\n")
            other = {self.connection: out, out: self.connection}
            try:
                while True:
                    for ready in select.select(list(other), [], [])[0]:
                        data = ready.recv(65536)
                        if not data:
                            return
                        other[ready].sendall(data)
            except OSError:
                pass


class Server(socketserver.ThreadingTCPServer):
    daemon_threads = True


def end_all():
    """Ends all that a command started and left, also what went into the background.

    Whatever loses its parent becomes a child of this process, so its own children come
    up in the next round.
    """
    found = False
    while True:
        children = " ".join(path.read_text() for path in pathlib.Path("/proc/self/task").glob("*/children")).split()
        if not children:
            return found
        for child in map(int, children):
            os.kill(child, signal.SIGKILL)
        for child in map(int, children):
            _, status = os.waitpid(child, 0)
            # One that had ended before wasn't left running.
            found = found or os.WIFSIGNALED(status) and os.WTERMSIG(status) == signal.SIGKILL


def attempt(command, limit, **settings):
    """Runs one command and prints how it ended. Returns whether it ran into the limit."""
    print(f"$ {command}", flush=True)
    start = time.monotonic()
    # A file and not a pipe, which a program that was left running would hold open.
    with tempfile.TemporaryFile() as output:
        started = subprocess.Popen(["sh", "-c", command], stdin=subprocess.DEVNULL, stdout=output,
                                   stderr=subprocess.STDOUT, **settings)
        try:
            code = started.wait(limit * 60)
        except subprocess.TimeoutExpired:
            code = None
            started.kill()
            started.wait()
        took = time.monotonic() - start
        left = end_all()
        output.seek(0)
        lines = output.read().decode(errors="replace").splitlines()
    print("\n".join(lines[-3:] if code == 0 else lines[-LINES:]))
    ended = f"ended by the limit of {limit:g} minutes" if code is None else f"exit code {code} after {took:.0f} seconds"
    print(f"=> {ended}, {len(lines)} lines of output")
    if left and code is not None:
        print("=> it left a program running, which is ended here and in the job unit")
    print(flush=True)
    return code is None


def main():
    parser = argparse.ArgumentParser(usage=__doc__)
    parser.add_argument("folder", type=pathlib.Path)
    parser.add_argument("--clone")
    parser.add_argument("--branch")
    parser.add_argument("--env", action="append", default=[])
    parser.add_argument("--limit", type=float, default=60)
    parser.add_argument("commands", nargs="+")
    args = parser.parse_args()

    os.umask(0o077)
    folder = args.folder.resolve()
    repo, home, cache = folder / "repo", folder / "home", folder / "cache"
    for each in (home, cache):
        each.mkdir(parents=True, exist_ok=True)
    if not repo.exists():
        if not args.clone or not args.branch:
            parser.error(f"{repo} isn't there yet, so --clone and --branch are needed")
        subprocess.run(["git", "clone", "--quiet", "--branch", args.branch, "--", args.clone, repo], check=True)
        # A check that pushes has nowhere to push to.
        subprocess.run(["git", "-C", repo, "remote", "remove", "origin"], check=True)

    server = Server(("127.0.0.1", 0), Proxy)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    proxy = f"http://127.0.0.1:{server.server_address[1]}"
    env = {
        "PATH": PATH,
        "HOME": str(home),
        "LANG": "C.UTF-8",
        "XDG_CACHE_HOME": str(cache),
        "GOMODCACHE": str(cache / "go-mod"),
        "npm_config_cache": str(cache / "npm"),
        "DOCKER_HOST": "unix:///nonexistent/docker.sock",
    }
    for name, value in ("HTTPS_PROXY", proxy), ("HTTP_PROXY", proxy), ("NO_PROXY", "localhost,127.0.0.1,::1"):
        env[name] = env[name.lower()] = value
    env.update(pair.split("=", 1) for pair in args.env)

    if ctypes.CDLL(None, use_errno=True).prctl(PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0) != 0:
        raise OSError(ctypes.get_errno(), "making this process the parent of what a command leaves")
    signal.signal(signal.SIGTERM, lambda *_: sys.exit("ended from outside"))
    try:
        too_long = [command for command in args.commands if attempt(command, args.limit, cwd=repo, env=env)]
    finally:
        end_all()  # when this is ended halfway
    if too_long:
        print(f"Ended by the limit of {args.limit:g} minutes, which --limit changes:")
        print("".join(f"  {command}\n" for command in too_long))

    with lock:
        hosts = sorted(name for name, passes in asked.items() if passes)
        others = sorted(name for name, passes in asked.items() if not passes)
    print("Hosts asked for:", ", ".join(hosts) or "none")
    if others:
        print("Refused, because the job unit lets only HTTPS on port 443 out:", ", ".join(others))


if __name__ == "__main__":
    sys.exit(main())
