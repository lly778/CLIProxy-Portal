#!/usr/bin/env python3
"""Write size-only host log metrics for the portal's storage dashboard."""

import argparse
import datetime
import glob
import json
import os
import pathlib
import stat
import subprocess
import tempfile


CONTAINERS = {
    "portal": "cliproxy-portal",
    "cpamp": "cpamp-cpa-manager-plus-1",
    "cpa": "cpamp-cli-proxy-api-1",
}
CPAMP_DATABASE = "/var/lib/docker/volumes/cpamp_cpa-manager-plus-data/_data/usage.sqlite"


def regular_file_size(path):
    try:
        info = os.stat(path)
    except OSError:
        return None
    return info.st_size if stat.S_ISREG(info.st_mode) else None


def docker_log_size(container):
    try:
        result = subprocess.run(
            ["docker", "inspect", "--format", "{{.LogPath}}", container],
            check=True,
            capture_output=True,
            text=True,
            timeout=10,
        )
    except (OSError, subprocess.SubprocessError):
        return None
    path = result.stdout.strip()
    return regular_file_size(path) if path else None


def docker_health(container):
    """Distinguish a clean stop from a stale probe or a crashed container."""
    try:
        probe = subprocess.run(
            ["docker", "inspect", "--format",
             "{{.State.Status}} {{.State.ExitCode}} {{.State.OOMKilled}} "
             "{{if .State.Health}}{{.State.Health.Status}}{{end}}", container],
            capture_output=True, text=True, timeout=4, check=True)
    except (OSError, subprocess.SubprocessError):
        return None
    state = probe.stdout.split()
    if len(state) >= 3 and state[0] == "exited":
        return "stopped" if state[1:3] == ["0", "false"] else "unhealthy"
    if len(state) == 4 and state[0] == "running" and state[3] in ("healthy", "unhealthy", "starting"):
        return state[3]
    return None


def sqlite_size(path):
    total = 0
    for suffix in ("", "-wal", "-shm"):
        try:
            info = os.lstat(str(path) + suffix)
        except FileNotFoundError:
            if suffix:
                continue
            return None
        except OSError:
            return None
        if not stat.S_ISREG(info.st_mode):
            return None
        total += info.st_size
    return total


def directory_size(path):
    """Count regular files once, without following directory/file symlinks.

    quota-home links back to the CLI directory; following it would double count.
    A disappearing child is normal during session pruning or WAL rotation.
    """
    def walk(current, root=False):
        try:
            info = os.lstat(current)
            if stat.S_ISLNK(info.st_mode):
                if root:
                    raise OSError("storage root is a symlink")
                return 0
            if stat.S_ISREG(info.st_mode):
                if root:
                    raise OSError("storage root is not a directory")
                return info.st_size
            if not stat.S_ISDIR(info.st_mode):
                return 0
            with os.scandir(current) as entries:
                return sum(walk(entry.path) for entry in entries)
        except FileNotFoundError:
            return 0
    try:
        return walk(path, root=True)
    except OSError:
        return None


def cpr_sizes(root):
    root = pathlib.Path(root)
    if not root.is_dir() or root.is_symlink():
        return {}
    sizes = {name: directory_size(root / name) if (root / name).is_dir() else None
             for name in ("postgres", "redis", "data", "logs")}
    for label, service in (("app", "codex-proxy-rs"), ("postgres", "postgres"), ("redis", "redis")):
        sizes[label + "_log"] = docker_log_size("codex-proxy-rs-" + service + "-1")
    return sizes


def cpr_health(root):
    """Only emit the status of the existing Docker probes, never inspect secrets."""
    root = pathlib.Path(root)
    if not root.is_dir() or root.is_symlink():
        return {}
    result = {}
    for label, service in (("app", "codex-proxy-rs"), ("postgres", "postgres"), ("redis", "redis")):
        status = docker_health("codex-proxy-rs-" + service + "-1")
        if status:
            result[label] = status
    return result


def collect(cpa_log_dir, agy_data_dir="/var/lib/cliproxy-agy", cpr_dir="/root/codex-proxy-rs/.runtime",
            cpamp_db=CPAMP_DATABASE):
    log_dir = pathlib.Path(cpa_log_dir)
    response_sizes = [regular_file_size(path) for path in glob.glob(str(log_dir / "v1-responses-*.log"))]
    return {
        "generated_at": datetime.datetime.now(datetime.timezone.utc).isoformat(),
        "cpa_main_log_bytes": regular_file_size(log_dir / "main.log"),
        "cpa_response_log_bytes": (
            sum(response_sizes)
            if log_dir.is_dir() and all(size is not None for size in response_sizes)
            else None
        ),
        "container_log_bytes": {label: docker_log_size(name) for label, name in CONTAINERS.items()},
        "agy_data_bytes": directory_size(agy_data_dir),
        "cpamp_health": docker_health(CONTAINERS["cpamp"]),
        "cpamp_bytes": sqlite_size(cpamp_db),
        "cpr_bytes": cpr_sizes(cpr_dir),
        "cpr_health": cpr_health(cpr_dir),
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--cpa-log-dir", required=True)
    parser.add_argument("--output", required=True)
    parser.add_argument("--agy-data-dir", default="/var/lib/cliproxy-agy")
    parser.add_argument("--cpr-dir", default="/root/codex-proxy-rs/.runtime")
    parser.add_argument("--cpamp-db", default=CPAMP_DATABASE)
    args = parser.parse_args()
    output = pathlib.Path(args.output)
    payload = json.dumps(collect(args.cpa_log_dir, args.agy_data_dir, args.cpr_dir, args.cpamp_db),
                         ensure_ascii=False, separators=(",", ":")) + "\n"
    fd, temporary = tempfile.mkstemp(prefix=".host-log-metrics-", dir=output.parent)
    try:
        os.fchmod(fd, 0o644)
        with os.fdopen(fd, "w", encoding="utf-8") as stream:
            stream.write(payload)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(temporary, output)
    finally:
        if os.path.exists(temporary):
            os.unlink(temporary)


if __name__ == "__main__":
    main()
