#!/usr/bin/env python3
"""Reads job files before they are committed, and says when their schedule works.

  read-job.py FOLDER

FOLDER is what becomes .claude/let-him-cook in the repo. It names every problem that
`cook apply` would refuse the files for, because there is no cook on the server yet. It
refuses a few things more, such as "90m30.5s" as a limit, and never less. A test compares
the two.

It names the settings that the files leave out, with the default that counts then. For each
schedule it then asks systemd for the start times, and shows in which hours of the next week
new work can start. It changes nothing.
"""

import datetime
import math
import pathlib
import re
import subprocess
import sys
import tomllib

WEEK = datetime.timedelta(days=7)
DAY = datetime.timedelta(days=1)
SHOWN = 4  # start times of each entry
ASKED = 2000  # which is a week of one every five minutes

problems = []
absent = []  # settings that the files leave at their default


def text(value):
    return type(value) is str and value.strip() != "" and value.isprintable()


def matches(pattern):
    return lambda value: type(value) is str and re.fullmatch(pattern, value, re.ASCII) is not None


def one_of(*values):
    return lambda value: type(value) is str and value in values


def whole(low, high=2**31 - 1):
    return lambda value: type(value) is int and low <= value <= high


def list_of(accept):
    return lambda value: type(value) is list and all(accept(item) for item in value)


def branch(value):
    return (text(value) and not re.search(r"[\s~^:?*\[\\]|\.\.|//|@\{", value)
            and not value.startswith(("-", "/")) and not value.endswith(("/", ".", ".lock")))


def lockable(value):
    return (text(value) and value == value.strip() and not re.search(r"[*?]", value)
            and all(part not in ("", ".", "..") for part in value.removesuffix("/").split("/")))


def variables(value):
    return type(value) is dict and all(
        re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", name, re.ASCII) and not name.startswith(("ANTHROPIC_", "CLAUDE_"))
        and type(content) is str and "\0" not in content for name, content in value.items())


def cost(value):
    return type(value) in (int, float) and math.isfinite(value) and value > 0


HOST = matches(r"([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]([a-z0-9-]*[a-z0-9])?")
LIMIT = matches(r"(?=.*[1-9])([0-9]{1,5}h)?([0-9]{1,5}m)?([0-9]{1,5}s)?")
MODEL = {
    "model": (matches(r"[A-Za-z0-9][A-Za-z0-9.\[\]-]*"), "the name of a model"),
    "effort": (one_of("low", "medium", "high", "xhigh", "max"), "low, medium, high, xhigh or max"),
}
REPO = {
    "format": (lambda value: type(value) is int and value == 1, "1"),
    "tracker": (one_of("github"), '"github"'),
    "base": (branch, "the name of a branch"),
    "checks": (list_of(text), "a list of commands"),
    "full_checks": (list_of(text), "a list of commands"),
    "hosts": (list_of(HOST), "a list of exact host names in lower case"),
    "env": (variables, "a table of texts, without names that start with ANTHROPIC_ or CLAUDE_"),
    "labels": {name: (text, "the name of a label") for name in ("ready", "in_progress", "waiting")},
}
JOB = {
    "kind": (one_of("issue"), '"issue"'),
    "lift": (list_of(one_of("ci-workflows")), '[] or ["ci-workflows"]'),
    "locked": (list_of(lockable), "a list of paths from the top of the repo, without . or .. or * or ?"),
    "max_open_pull_requests": (lambda value: value == "none" or whole(1)(value), 'a whole number from 1, or "none"'),
    "build": MODEL,
    "review": MODEL,
    "fix_rounds": (whole(0), "a whole number from 0"),
    "session_limit": {"time": (LIMIT, 'a time such as "2h"'), "usd": (cost, "a number above 0")},
    "checks_limit": (LIMIT, 'a time such as "30m"'),
    "keep_logs_days": (whole(1), "a whole number from 1"),
    "schedule": (list_of(lambda item: type(item) is dict), "a list of [[schedule]] tables, or []"),
}
START = {
    "start": (text, "a time in systemd's format"),
    "stop": (matches(r"none|([01][0-9]|2[0-3]):[0-5][0-9]"), 'a time such as "07:00", or "none"'),
    "max_5h": (whole(1, 100), "a whole number from 1 to 100"),
    "max_week": (whole(1, 100), "a whole number from 1 to 100"),
}
OPTIONAL = {"locked": "[]"}  # with what counts when it isn't there


def read(where, values, rules):
    """Notes what is wrong with a table."""
    for name in values.keys() - rules.keys():
        problems.append(f"{where}: {name} isn't a setting that cook knows")
    for name, rule in rules.items():
        if name not in values:
            if name in OPTIONAL:
                absent.append(f"{where}: {name}, which then is {OPTIONAL[name]}")
            else:
                problems.append(f"{where}: {name} is missing")
        elif type(rule) is dict:
            if type(values[name]) is dict:
                read(f"{where}, {name}", values[name], rule)
            else:
                problems.append(f"{where}: {name} has to be a table")
        elif not rule[0](values[name]):
            problems.append(f"{where}: {name} is {values[name]!r}, but it has to be {rule[1]}")


def parse(folder, name):
    try:
        return tomllib.loads((folder / name).read_bytes().decode())
    except FileNotFoundError:
        problems.append(f"{name}: the file is missing")
    except ValueError as error:  # also when it isn't UTF-8
        problems.append(f"{name}: it can't be read as TOML: {error}")
    return None


def read_files(folder):
    """Returns the settings of each job by its name."""
    repo = parse(folder, "repo.toml")
    if repo is not None:
        read("repo.toml", repo, REPO)
        labels = repo.get("labels")
        if type(labels) is dict:
            names = [name.lower() for name in labels.values() if type(name) is str]
            if len(set(names)) < len(names):
                problems.append("repo.toml, labels: ready, in_progress and waiting have to be three labels")

    names = set()
    for path in sorted(folder.rglob("*")):
        if path.is_dir() and not path.is_symlink():
            continue
        name = path.relative_to(folder).as_posix()
        found = re.fullmatch(r"jobs/([A-Za-z0-9][A-Za-z0-9._-]*)/(job\.toml|instructions\.md)", name, re.ASCII)
        if path.is_symlink():
            problems.append(f"{name}: it is a link, and has to be an ordinary file")
        elif found:
            names.add(found[1])
        elif name != "repo.toml":
            problems.append(f"{name}: cook reads no file with this name")
    if not names:
        problems.append("jobs: there is no job")

    jobs = {}
    for name in sorted(names):
        job = parse(folder, f"jobs/{name}/job.toml")
        if job is not None:
            read(f"jobs/{name}/job.toml", job, JOB)
            if JOB["schedule"][0](job.get("schedule")):
                for number, entry in enumerate(job["schedule"], 1):
                    read(f"jobs/{name}/job.toml, schedule {number}", entry, START)
            jobs[name] = job
        try:
            (folder / f"jobs/{name}/instructions.md").read_bytes().decode()
        except FileNotFoundError:
            problems.append(f"jobs/{name}/instructions.md: the file is missing")
        except ValueError:
            problems.append(f"jobs/{name}/instructions.md: it isn't UTF-8 text")
    return jobs


def starts_of(where, entry):
    """Returns the next start times of one entry, in the server's own time."""
    said = subprocess.run(["systemd-analyze", "calendar", f"--iterations={ASKED}", "--", entry["start"]],
                          env={"PATH": "/usr/bin:/bin", "LC_ALL": "C"}, capture_output=True, text=True)
    if said.returncode:
        problems.append(f"{where}: start is {entry['start']!r}, which systemd doesn't accept as a time")
        return []
    found = re.findall(r"^ *(?:Next elapse|Iteration #\d+): \w+ (\S+ \S+)", said.stdout, re.MULTILINE)
    return [datetime.datetime.fromisoformat(at) for at in found]


def stop_after(at, stop):
    """Returns the first time after a start that a clock shows the stop time, as cook does."""
    hour, minute = map(int, stop.split(":"))
    end = at.replace(hour=hour, minute=minute, second=0, microsecond=0)
    return end if end > at else end + DAY


def spans_of(entries, starts, until):
    """Returns when new work can start, as [entry, from, to].

    A start that comes during a shift puts its own stop time in force. Of two at the same
    time, the later one in the file wins.
    """
    # Before the first start that is unknown, all others are known.
    until = min([until] + [times[-1] for times in starts if len(times) == ASKED])
    events = sorted({at: number for number, times in enumerate(starts) for at in times if at <= until}.items())
    spans = []
    for (at, number), following in zip(events, events[1:] + [(until, None)]):
        stop = entries[number]["stop"]
        end = following[0]
        if stop != "none":
            # Nothing is known to follow the last one, so it goes on until its stop time.
            end = stop_after(at, stop) if following[1] is None else min(end, stop_after(at, stop))
        if spans and spans[-1][0] == number and spans[-1][2] == at:
            spans[-1][2] = end
        else:
            spans.append([number, at, end])
    return spans


def moment(at):
    return f"{at:%a %d %b %H:%M}"


def show(name, entries, starts):
    print(f"\n{name}:")
    if not entries:
        print("  no start times, so runs are only started by hand")
        return
    for number, (entry, times) in enumerate(zip(entries, starts), 1):
        following = ", ".join(map(moment, times[:SHOWN])) or "never"
        print(f"  start {number}, {entry['start']}, stop {entry['stop']}, "
              f"up to {entry['max_5h']}% of 5 hours and {entry['max_week']}% of the week. Next: {following}")

    print("  New work can start (what is going then still finishes):")
    spans = spans_of(entries, starts, datetime.datetime.now() + WEEK)
    for number, begin, end in spans:
        if entries[number]["stop"] == "none":
            print(f"    from {moment(begin)}, start {number + 1}: at each start until nothing is left, without a stop time")
        else:
            print(f"    from {moment(begin)} to {moment(end)}, start {number + 1}")
    if not spans:
        print("    not in the next week")
    for number, (entry, times) in enumerate(zip(entries, starts), 1):
        if entry["stop"] == "none":
            continue
        pairs = list(zip(times, times[1:]))
        # The start times go on past the stop time when no longer break is around it than
        # usual. Over a night or a weekend without any, the next one begins a new stretch.
        usual = min((following - at for at, following in pairs), default=DAY)
        for at, following in pairs:
            if following - at < min(2 * usual, DAY / 2) and stop_after(at, entry["stop"]) <= following:
                print(f"  CAREFUL: start {number} has a start time at {following:%H:%M}, which doesn't come before its stop time "
                      f"{entry['stop']}. That start goes on until {entry['stop']} of the next day. Have the start times end before it.")
                break


def main():
    if len(sys.argv) != 2 or sys.argv[1].startswith("-"):
        sys.exit(__doc__)
    folder = pathlib.Path(sys.argv[1])
    jobs = read_files(folder)
    if not problems:
        starts = {name: [starts_of(f"jobs/{name}/job.toml, schedule {number}", entry)
                         for number, entry in enumerate(job["schedule"], 1)] for name, job in jobs.items()}
    if problems:
        sys.exit("cook apply would refuse these files:\n  " + "\n  ".join(problems))
    print("cook can read these files.")
    if absent:
        print("These settings aren't in them, such as because a newer version added them:\n  " + "\n  ".join(absent))
    for name, job in jobs.items():
        show(name, job["schedule"], starts[name])


if __name__ == "__main__":
    main()
