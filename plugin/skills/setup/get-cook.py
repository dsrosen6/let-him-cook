#!/usr/bin/env python3
"""Looks for cook on this server, and installs the version that belongs to this plugin.

  get-cook.py            only looks, and changes nothing
  get-cook.py --install  downloads cook to ~/.local/bin/cook, if this server has none

The download has to match the checksum in this plugin. A cook that is there already stays as
it is, and so does any other program with that name. It ends with an error as long as there
is no cook to go on with.

`cook update` has the same rules for the download, in internal/update/update.go.
"""

import hashlib
import http.client
import json
import os
import pathlib
import platform
import re
import signal
import subprocess
import sys
import tempfile
import urllib.request

PLUGIN = pathlib.Path(__file__).resolve().parents[2]
HOME = pathlib.Path.home()
TARGET = HOME / ".local/bin/cook"
MODULE = b"path\tgithub.com/dsrosen6/let-him-cook\n"  # which Go writes into the program
KINDS = {"x86_64": "amd64", "aarch64": "arm64"}
LARGEST = 256 << 20
PLUGINS = HOME / ".claude/plugins"  # Claude Code adds folders in here to the PATH of its own commands


def is_cook(path):
    """Says whether a file is this cook, without running it: any program can have that name."""
    try:
        with open(path, "rb") as file:
            return file.read(4) == b"\x7fELF" and MODULE in file.read()
    except OSError:
        return False


def sum_of(path):
    with open(path, "rb") as file:
        return hashlib.file_digest(file, "sha256").hexdigest()


def started_by_timers():
    """Returns the cook that the schedules on this server start."""
    for unit in sorted((HOME / ".config/systemd/user").glob("let-him-cook-*.service")):
        try:
            found = re.search(r'^ExecStart="@(.*)" cook ', unit.read_text(), re.MULTILINE)
        except OSError:
            continue
        if found:
            path = re.sub(r'\\(["\\])|%(%)', lambda m: m[1] or m[2], found[1])
            if is_cook(path):
                return pathlib.Path(path)
    return None


def path_of_terminal():
    """Returns the PATH of a new terminal, or None. This process has that of Claude Code."""
    shell = os.environ.get("SHELL") or "/bin/sh"
    env = {name: os.environ[name] for name in ("HOME", "USER", "LOGNAME", "LANG") if name in os.environ}
    env |= {"SHELL": shell, "TERM": "dumb", "PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
    try:
        said = subprocess.run([shell, "-l", "-i", "-c", r"""printf '\n<PATH>%s</PATH>\n' "$PATH" """], env=env, timeout=20,
                              stdin=subprocess.DEVNULL, capture_output=True, text=True, errors="replace", start_new_session=True)
    except (OSError, subprocess.TimeoutExpired):
        return None
    found = re.search(r"<PATH>(.*)</PATH>", said.stdout)
    return found and found[1]


def called_cook(path):
    """Returns every program called cook on a PATH, in its order."""
    found = []
    for folder in path.split(":"):
        program = pathlib.Path(folder or ".") / "cook"
        if os.path.isfile(program) and os.access(program, os.X_OK) and program not in found:
            found.append(program)
    return found


def say_order(cook, path, known):
    """Says what the word cook starts in a terminal."""
    whose = "In a new terminal" if known else "On this PATH, because that of a new terminal couldn't be read"
    first = next(iter(called_cook(path)), None)
    if first and first.samefile(cook):
        print(f"{whose}, cook starts this one.")
        return
    if first:
        print(f"{whose}, cook starts another program, which comes first on PATH: {first}")
    else:
        print(f"{whose}, cook isn't found, because {cook.parent} isn't on PATH.")
    shell = pathlib.Path(os.environ.get("SHELL") or "sh").name
    if shell == "fish":
        print(f"To change that, run this once: fish_add_path --move '{cook.parent}'")
    else:
        file = {"zsh": "~/.zshrc", "bash": "~/.bashrc"}.get(shell, "~/.profile")
        print(f"To change that, put this line at the end of {file} and open a new terminal:\n  export PATH=\"{cook.parent}:$PATH\"")
    print(f"Until then, write the whole path: {cook}")


def release():
    """Returns the version of this plugin, the address of its download, and the checksum."""
    manifest = json.loads((PLUGIN / ".claude-plugin/plugin.json").read_text())
    version = manifest["version"]
    kind = KINDS.get(platform.machine())
    if platform.system() != "Linux" or not kind:
        sys.exit(f"There is no cook for this kind of server, which is {platform.system()} on {platform.machine()}.")
    name = "cook-linux-" + kind
    try:
        lines = (PLUGIN / "checksums.txt").read_text().splitlines()
    except FileNotFoundError:
        sys.exit("This plugin has no checksums.txt, so nothing can show that a download is the right one, and nothing was "
                 "installed. Only a released plugin has one. Install that with: "
                 "claude plugin marketplace add dsrosen6/skills && claude plugin install let-him-cook@dsrosen6")
    for line in lines:
        checksum, _, file = line.partition("  ")
        if file == name and re.fullmatch("[0-9a-f]{64}", checksum):
            return version, f"{manifest['repository']}/releases/download/v{version}/{name}", checksum
    sys.exit(f"Version {version} has no {name}, so there is none for this kind of server, and nothing was installed.")


def install(address, checksum):
    """Downloads cook beside its place, and puts it there only once its checksum is right."""
    signal.signal(signal.SIGTERM, lambda *_: sys.exit("It was ended, so nothing was installed."))
    try:
        TARGET.parent.mkdir(parents=True, exist_ok=True)
        number, beside = tempfile.mkstemp(dir=TARGET.parent, prefix=".cook-")
    except OSError as error:
        sys.exit(f"This account can't write in {TARGET.parent}, so nothing was installed: {error}")
    try:
        with open(number, "wb") as file:
            request = urllib.request.Request(address, headers={"User-Agent": "let-him-cook"})
            size = 0
            with urllib.request.urlopen(request, timeout=60) as answer:
                while part := answer.read(1 << 20):
                    size += len(part)
                    if size > LARGEST:
                        raise OSError(f"it is larger than {LARGEST >> 20} MB")
                    file.write(part)
            file.flush()
            os.fsync(file.fileno())
        got = sum_of(beside)
        if got != checksum:
            sys.exit(f"The download {address} has the checksum {got}, and the plugin says {checksum}, so it isn't what was "
                     "released, and nothing was installed. Try again, and if that doesn't help, report it at "
                     "https://github.com/dsrosen6/let-him-cook/issues")
        os.chmod(beside, 0o755)  # the job account has to be able to run it
        os.link(beside, TARGET)  # which fails when something is there by now, where a rename would replace it
    except FileExistsError:
        sys.exit(f"Something else was put at {TARGET} meanwhile, so nothing was installed. Look again with: get-cook.py")
    except (OSError, http.client.HTTPException) as error:
        sys.exit(f"Installing {address} as {TARGET} failed, so nothing was installed: {error}")
    finally:
        os.unlink(beside)


def main():
    if sys.argv[1:] not in ([], ["--install"]):
        sys.exit(__doc__)
    if os.getuid() == 0:
        sys.exit("This was started as root. Start it from your own account, because cook works as that.")
    known = path_of_terminal()
    path = known or ":".join(folder for folder in os.environ.get("PATH", "").split(":")
                             if not pathlib.Path(folder).is_relative_to(PLUGINS))

    there = [started_by_timers(), TARGET, *called_cook(path)]
    cook = next((program for program in there if program and is_cook(program)), None)
    if not cook and os.path.lexists(TARGET):
        sys.exit(f"Another program is at {TARGET}, where cook belongs. It stays as it is, and nothing was installed.\n"
                 "Move it to another folder or give it another name first, if nothing else needs it there.")
    version, address, checksum = release() if not cook or (PLUGIN / "checksums.txt").exists() else (None, None, None)
    if cook:
        print(f"cook is on this server already: {cook}")
        if checksum is None:
            print("Whether it is the version of this plugin can't be told, because the plugin has no checksums.txt.")
        elif sum_of(cook) == checksum:
            print(f"It is version {version}, as released and as this plugin has it.")
        else:
            print(f"It isn't version {version} as released, which this plugin has. It stays as it is. To change to that one, run: {cook} update")
    elif sys.argv[1:]:
        print(f"Downloading {address}", flush=True)
        install(address, checksum)
        cook = TARGET
        print(f"Installed version {version} of cook, whose checksum is the one in this plugin: {cook}")
    else:
        print(f"There is no cook on this server yet. This would install version {version} as {TARGET}, from {address}")
        print("Other programs called cook in a new terminal, which stay as they are: "
              + (", ".join(map(str, called_cook(path))) or "none"))
        sys.exit(1)
    say_order(cook, path, known)


if __name__ == "__main__":
    main()
