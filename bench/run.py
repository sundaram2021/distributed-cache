"""Start disposable loopback servers, benchmark, check replies, and emit JSONL."""
import argparse
import contextlib
import json
from pathlib import Path
import secrets
import shutil
import socket
import subprocess
import tempfile
import time
import urllib.request

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("--baseline", type=Path, help="optional pre-change cache executable")
parser.add_argument("--rounds", type=int, default=3)
parser.add_argument("--case", action="append", help="limit to specified case(s)")
parser.add_argument("--churn-budget-mib", type=int,
                    help="revision budget for the unique-key test (64 MiB, or 128 with --baseline)")
args = parser.parse_args()
if args.churn_budget_mib is None:
    args.churn_budget_mib = 128 if args.baseline else 64
if not 0 < args.churn_budget_mib < (1 << 43):
    parser.error("--churn-budget-mib must be a positive number of MiB that fits in int64")
root = Path(__file__).resolve().parents[1]
http = urllib.request.build_opener(urllib.request.ProxyHandler({}))
# mode, clients, pipeline, total commands, value bytes, keys
cases = {
    "get": ("get", 128, 64, 1048576, 128, 8192),
    "set": ("set", 128, 64, 1048576, 128, 8192),
    "mixed": ("mixed", 128, 64, 1048576, 128, 8192),
    "single": ("mixed", 128, 1, 131072, 128, 8192),
    "large": ("mixed", 128, 16, 262144, 4096, 8192),
    "churn": ("churn", 128, 64, 1048576, 128, 0),
    "raft-get": ("get", 64, 1, 16384, 128, 256),
    "raft-set": ("set", 64, 1, 8192, 128, 256),
    "sustained": ("mixed", 128, 128, 8388608, 128, 8192),
}


def ports(n):
    with contextlib.ExitStack() as stack:
        sockets = [stack.enter_context(socket.socket()) for _ in range(n)]
        for s in sockets:
            s.bind(("127.0.0.1", 0))
        return [s.getsockname()[1] for s in sockets]


def wait_until(check, processes):
    end = time.monotonic() + 20
    while time.monotonic() < end:
        if any(p.poll() is not None for p in processes):
            raise RuntimeError("server exited before benchmark")
        try:
            result = check()
            if result is not None:
                return result
        except (OSError, ValueError):
            pass
        time.sleep(.05)
    raise TimeoutError("server readiness")


def start(engine, binary, raft, folder, processes, revision_budget):
    def launch(*argv):
        processes.append(subprocess.Popen([binary, *argv], cwd=folder, stdout=subprocess.DEVNULL,
                                          stderr=subprocess.DEVNULL))

    if engine == "redis":
        port, = ports(1)
        launch("--port", str(port), "--bind", "127.0.0.1", "--save", "", "--appendonly", "no")

        def ping():
            with socket.create_connection(("127.0.0.1", port), 1) as c:
                c.sendall(b"*1\r\n$4\r\nPING\r\n")
                if c.recv(7) == b"+PONG\r\n":
                    return port
        return wait_until(ping, processes)

    config = {"server": {"rate_limit_rps": 100000000}, "cache": {"enable_compression": False}}
    if revision_budget is not None:
        config["cache"]["version_budget_bytes"] = revision_budget
    (folder / "config.json").write_text(json.dumps(config))
    count = 3 if raft else 1
    all_ports = ports(2 * count)
    urls = [f"127.0.0.1:{p}" for p in all_ports[:count]]
    resp = all_ports[count:]
    spec = ",".join(f"n{i}=http://{u}" for i, u in enumerate(urls))
    (folder / "peer.token").write_text(secrets.token_hex(32))
    for i, addr in enumerate(urls):
        flags = ["-node-id", f"n{i}", "-raft-dir", f"node{i}", "-raft-members", spec,
                 "-peer-token-file", "peer.token"] if raft else []
        launch("-port", addr, "-resp", f"127.0.0.1:{resp[i]}", "-config", "config.json", *flags)

    def ready():
        for i, addr in enumerate(urls):
            with http.open(f"http://{addr}/readyz", timeout=2):
                if not raft:
                    return resp[i]
            with http.open(f"http://{addr}/cluster/status", timeout=2) as r:
                if json.load(r)["state"] == "Leader":
                    return resp[i]
    return wait_until(ready, processes)


def high_water(pid):
    path = Path(f"/proc/{pid}/status")
    if path.exists():
        for line in path.read_text().splitlines():
            if line.startswith("VmHWM:"):
                return int(line.split()[1])
    return None


def run(engine, binary, case, iteration, load):
    mode, clients, depth, commands, size, keys = cases[case]
    raft = case.startswith("raft-")
    # The old build retains one revision for each of the 524,288 unique
    # keys. Give both Go builds the same headroom for this workload only.
    budget = args.churn_budget_mib << 20 if case == "churn" and engine != "redis" else None
    with tempfile.TemporaryDirectory() as directory:
        processes = []
        try:
            port = start(engine, binary, raft, Path(directory), processes, budget)
            cmd = [load, "-port", str(port), "-clients", str(clients), "-depth", str(depth),
                   "-n", str(commands), "-mode", mode, "-keys", str(keys or 1), "-bytes", str(size)]
            r = subprocess.run(cmd, capture_output=True, text=True, timeout=330)
            result = {"case": case, "round": iteration, "engine": engine, "keys": keys}
            if budget is not None:
                result["version_budget_bytes"] = budget
            if not raft:
                result["peak_rss_kib"] = high_water(processes[0].pid)
            if r.returncode:
                raise RuntimeError(f"{result}: {r.stderr}")
            result.update(json.loads(r.stdout))
            print(json.dumps(result), flush=True)
        finally:
            for p in processes:
                if p.poll() is None:
                    p.terminate()
            for p in processes:
                try:
                    p.wait(5)
                except subprocess.TimeoutExpired:
                    p.kill()
                    p.wait()


with tempfile.TemporaryDirectory() as build_dir:
    cache = Path(build_dir) / "cache"
    load = Path(build_dir) / "load"
    for binary, source in [(cache, "./cmd"), (load, "./bench/load")]:
        subprocess.run(["go", "build", "-o", binary, source], cwd=root, check=True)
    for case in args.case or [name for name in cases if name != "sustained"]:
        engines = [("cache", cache)]
        if not case.startswith("raft-"):
            engines.append(("redis", shutil.which("redis-server") or "redis-server"))
        if args.baseline:
            engines.append(("baseline", args.baseline.resolve()))
        for iteration in range(1, args.rounds + 1):
            for name, path in engines:
                run(name, path, case, iteration, load)
            engines = engines[1:] + engines[:1]
