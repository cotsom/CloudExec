#!/usr/bin/env python3
"""Build and exercise the real CLI against local synthetic exporters (stdlib only)."""
import argparse
import json
import os
from pathlib import Path
import re
import signal
import subprocess
import tempfile
import time
import urllib.error
import urllib.request

ROOT = Path(__file__).resolve().parents[2]
ANSI = re.compile(r"\x1b\[[0-9;]*m")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path)
    parser.add_argument("--keep-lab", action="store_true", help="Leave fixtures running after tests")
    parser.add_argument("--race", action="store_true", help="Instrument both the real CLI and lab with Go's race detector")
    args = parser.parse_args()
    out = (args.out or Path(tempfile.mkdtemp(prefix="cloudexec-exporter-e2e-"))).resolve()
    out.mkdir(parents=True, exist_ok=True)
    env = os.environ.copy()
    env.setdefault("GOCACHE", str(Path(tempfile.gettempdir()) / "cloudexec-e2e-go-cache"))
    for key in list(env):
        if key.lower() in ("http_proxy", "https_proxy", "all_proxy", "no_proxy"):
            env.pop(key)
    env["NO_PROXY"] = "127.0.0.1,::1"
    if args.race:
        env["GORACE"] = "atexit_sleep_ms=0 halt_on_error=1"
    binary, lab_binary = out / "clx", out / "exporterlab"
    for target, package in [(binary, "."), (lab_binary, "./tools/exporterlab")]:
        subprocess.run(["go", "build", "-mod=readonly", *(["-race"] if args.race else []), "-o", str(target), package], cwd=ROOT, env=env, check=True)
    lab_log = open(out / "lab.log", "w")
    (out / "manifest.json").unlink(missing_ok=True)
    lab = subprocess.Popen([str(lab_binary), "--manifest", str(out / "manifest.json"), "--password=LAB_ONLY_RUNTIME"], cwd=ROOT, env=env, stdout=lab_log, stderr=subprocess.STDOUT, start_new_session=True)
    lab_log.close()
    def stop_lab():
        if lab.poll() is None:
            lab.terminate()
            try: lab.wait(timeout=5)
            except subprocess.TimeoutExpired: lab.kill(); lab.wait()
    deadline = time.monotonic() + 10
    while not (out / "manifest.json").exists():
        if lab.poll() is not None or time.monotonic() > deadline:
            stop_lab()
            raise RuntimeError("lab startup failed: " + (out / "lab.log").read_text())
        time.sleep(0.02)
    manifest = json.loads((out / "manifest.json").read_text())
    profiles = manifest["profiles"]
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    results = []

    def control(path):
        with opener.open(manifest["control"] + path, timeout=5) as response:
            data = response.read()
        return json.loads(data) if path == "/stats" else data

    def reset():
        # A timed-out handler may still be unwinding its canceled request.
        for attempt in range(50):
            try:
                control("/reset")
                return
            except urllib.error.HTTPError as error:
                if error.code != 409:
                    raise
                time.sleep(0.02)
        raise RuntimeError("fixture requests did not finish")

    def case(name, argv, checks=(), extra_env=None, expected_exit=0, limit=20):
        reset()
        case_env = env.copy()
        case_env.update(extra_env or {})
        started = time.monotonic()
        try:
            process = subprocess.run([str(binary), "exporters", *argv], cwd=ROOT, env=case_env, text=True, capture_output=True, timeout=limit)
            elapsed = time.monotonic() - started
            raw = process.stdout
            text = ANSI.sub("", raw)
            stats = control("/stats")
            failures = []
            if process.returncode != expected_exit:
                failures.append(f"exit {process.returncode}, expected {expected_exit}")
            if "request failed" in text or "fatal error:" in text or "DATA RACE" in process.stderr:
                failures.append("unexpected network-error/race/panic output")
            if stats["unexpected_requests"]:
                failures.append("unexpected downstream/profile request")
            for description, check in checks:
                if not check(text, raw, stats, elapsed):
                    failures.append(description)
            record = {"name": name, "passed": not failures, "failures": failures, "seconds": round(elapsed, 3), "argv": argv, "exit": process.returncode, "stats": stats}
            (out / (name + ".stdout.txt")).write_text(text)
            (out / (name + ".stderr.txt")).write_text(process.stderr)
        except subprocess.TimeoutExpired:
            record = {"name": name, "passed": False, "failures": ["CLI timed out/deadlocked"], "argv": argv}
        except Exception as error:
            record = {"name": name, "passed": False, "failures": [f"{type(error).__name__}: {error}"], "argv": argv}
        results.append(record)
        print(("PASS " if record["passed"] else "FAIL ") + name + (": " + "; ".join(record["failures"]) if record["failures"] else ""), flush=True)

    def one(name, checks=(), more=(), label=None):
        return case(label or name, ["127.0.0.1", "--port", str(profiles[name]["port"]), "--timeout", "0.15", *more], checks)

    def has(fragment):
        return ("missing " + fragment, lambda text, raw, stats, elapsed: fragment in text)

    def lacks(fragment):
        return ("unexpected " + fragment, lambda text, raw, stats, elapsed: fragment not in text)

    def no_false_findings():
        return [lacks(" - found"), lacks("secret:"), lacks("route detected")]

    try:
        names = {"node-runtime": "Node", "postgres": "Postgres", "redis": "Redis", "kafka": "Kafka", "pgbouncer": "PgBouncer", "elasticsearch": "Elasticsearch", "blackbox": "Blackbox", "pve": "Proxmox"}
        for name, title in names.items():
            one(name, [has(f"detected {title} Exporter (metrics)"), ("wrong metrics color", lambda text, raw, stats, elapsed: any("\x1b[32m" in line and " - found (Prometheus metrics)" in line for line in raw.splitlines())), ("wrong identification color", lambda text, raw, stats, elapsed: any("\x1b[34m" in line and "(metrics)" in line for line in raw.splitlines()))])
        one("node-runtime", [has("/debug/vars - found (Go expvar)"), has("/debug/pprof/ - found (Go pprof index)"), has("/debug/pprof/cmdline - found"), has("--password=LAB_ONLY_RUNTIME"), ("root was requested before endpoints", lambda t,r,s,e: s["first_path"]["node-runtime"] == "/debug/vars" and s["last_path"]["node-runtime"] == "/"), ("wrong secret color", lambda t,r,s,e: any("\x1b[31m" in line and "secret:" in line for line in r.splitlines()))], label="real-go-expvar-pprof-and-colors")
        one("postgres", [has("secret: postgresql://lab:LAB_ONLY_POSTGRES@127.0.0.1/lab"), has("/probe - probe route detected"), lacks("relay confirmed")], ["--relay"], label="postgres-secret-and-probe")
        one("redis", [has("/scrape - scrape route detected"), ("duplicate scrape request", lambda t,r,s,e: s["requests"]["redis"]["/scrape"] == 1)], ["--relay"], label="redis-down-backend-and-relay-flag")
        one("blackbox-module", [has("module required"), lacks("secret:")])
        one("debug-vars-denied", [has("/debug - found (Go expvar)"), has("/debug/vars - access denied (HTTP 403"), lacks("/debug/vars - found"), has("--password=LAB_ONLY_DEBUG")])
        one("compat-cmdline", [has("/debug/vars/cmdline - found (cmdline JSON)"), has("--password=LAB_ONLY_COMPAT"), lacks("/debug/vars - found")])
        one("pprof-only", [has("/debug/pprof/ - found"), has("--password=LAB_ONLY_PPROF"), lacks("/debug/vars - found")])
        one("single-argv", [has("/debug/pprof/cmdline - found"), lacks("secret:")])
        for name in ["catchall", "login-redirect", "protected", "malformed", "wrong-status"]:
            one(name, no_false_findings())
        for name in ["slash-metrics", "redirect-metrics"]:
            one(name, [has(" - found (Prometheus metrics)"), has("detected Redis Exporter"), ("slash path missing or requested twice", lambda t,r,s,e,n=name: s["requests"][n].get("/metrics/",0) == 1)])
        for name in ["eof", "truncated", "reset", "timeout", "oversized"]:
            one(name, [has("/metrics - found"), lacks("EOF"), lacks("request failed"), ("timeout did not bound scan", lambda t,r,s,e: e < 3)])
        one("eof-only", [("EOF-only profile must be silent", lambda t,r,s,e: not t.strip())])
        one("connection-refused", [("closed port must be silent", lambda t,r,s,e: not t.strip()), ("closed port did not finish promptly", lambda t,r,s,e: e < 3)])
        one("generic-openmetrics", [has("/metrics - found (Prometheus metrics)"), lacks("detected Node"), lacks("secret:")])
        one("tls-redirect", [has("/debug/vars - found"), has("detected Node Exporter"), has("--password=LAB_ONLY_RUNTIME")])
        one("html-conflict", [has("detected Postgres Exporter (metrics)"), has("HTML hint: Redis Exporter"), lacks("detected Redis Exporter")])
        one("pprof-error", [has("/debug/pprof/ - found"), lacks("/debug/pprof/cmdline - found"), lacks("secret:")])
        first, last = profiles["node-runtime"]["port"], profiles["pve"]["port"]
        case("inclusive-range", ["127.0.0.1", "--port", f"{first}-{last}", "--threads", "3", "--timeout", "0.15"], [*(has(f"detected {title} Exporter") for title in names.values()), ("range boundaries escaped", lambda t,r,s,e: set(map(int,s["ports"])) == set(range(first,last+1))), ("thread cap violated", lambda t,r,s,e: 2 <= s["peak"] <= 3)])
        case("mixed-full-range-failure-isolation", ["127.0.0.1","--port",f"{manifest['first_port']}-{manifest['last_port']}","--threads","4","--timeout","0.15","--relay"], [*(has(f"detected {title} Exporter") for title in names.values()), ("sentinel port contacted",lambda t,r,s,e: "outside-before" not in s["requests"] and "outside-after" not in s["requests"]), ("one failing fixture stalled other exporters",lambda t,r,s,e: e < 8)])
        hosts = out / "hosts.txt"
        hosts.write_text("127.0.0.1\n\n 127.0.0.1 \n127.0.0.1\n127.0.0.1\n")
        case("host-list-global-concurrency", ["-i",str(hosts),"--port",f"{first}-{last}","--threads","3","--timeout","0.15"], [("thread cap multiplied by hosts",lambda t,r,s,e: 2 <= s["peak"] <= 3), ("jobs lost",lambda t,r,s,e: all(s["requests"][name].get("/",0)==4 for name in names))])
        case("single-worker-no-deadlock", ["-i",str(hosts),"--port",str(profiles["malformed"]["port"]),"--threads","1"], [*no_false_findings(), ("worker lost jobs",lambda t,r,s,e: s["requests"]["malformed"].get("/",0)==4)])
        case("loopback-cidr", ["127.0.0.1/32","--port",str(profiles["redis"]["port"])], [has("detected Redis Exporter")])
        if "ipv6_port" in manifest:
            case("ipv6", ["::1","--port",str(manifest["ipv6_port"])], [has("http://[::1]:"), has("detected Redis Exporter")])
        else:
            results.append({"name":"ipv6","passed":None,"skipped":"IPv6 loopback unavailable"})
        case("default-9100-9999-proxy-isolated", ["exporterlab.invalid","--threads","25","--timeout","0.15"], [has(":9155/metrics - found"), ("default range is wrong",lambda t,r,s,e: set(map(int,s["ports"]))==set(range(9100,10000)))], {"HTTP_PROXY":manifest["control"],"NO_PROXY":""}, limit=60)
        for name, flags in [("invalid-port",["--port","0"]),("reversed-range",["--port","9200-9100"]),("overflow-port",["--port","65536"]),("invalid-threads",["--threads","0"]),("invalid-timeout",["--timeout","0"]),("missing-target",[]),("verbose-not-supported",["--verbose"])]:
            case(name, flags, [("validation contacted a fixture", lambda t,r,s,e: not s["ports"])], expected_exit=1)
        empty_hosts=out/"empty-hosts.txt"; empty_hosts.write_text("")
        case("empty-input-list", ["-i",str(empty_hosts)], [("empty list should be silent",lambda t,r,s,e: not t.strip() and not s["ports"])])
        reset()
        proc=subprocess.Popen([str(binary),"exporters","127.0.0.1","--port",str(profiles["timeout"]["port"]),"--timeout","5"],cwd=ROOT,env=env,stdout=subprocess.PIPE,stderr=subprocess.PIPE,text=True)
        for _ in range(100):
            if control("/stats")["requests"].get("timeout"): break
            time.sleep(0.02)
        started=time.monotonic(); proc.send_signal(signal.SIGINT)
        try:
            stdout,stderr=proc.communicate(timeout=2)
            results.append({"name":"interrupt-exits","passed":proc.returncode!=0 and time.monotonic()-started<2,"exit":proc.returncode})
        except subprocess.TimeoutExpired:
            proc.kill(); proc.communicate(); results.append({"name":"interrupt-exits","passed":False,"failures":["process survived SIGINT"]})
    finally:
        if not args.keep_lab:
            stop_lab()
        if "DATA RACE" in (out/"lab.log").read_text():
            results.append({"name":"lab-race-detector","passed":False,"failures":["lab data race detected"]})
        report={"manifest":manifest,"cases":results,"passed":sum(r.get("passed") is True for r in results),"failed":sum(r.get("passed") is False for r in results),"skipped":sum(r.get("passed") is None for r in results),"race_instrumented":args.race,"lab_left_running":args.keep_lab,"limitations":["Synthetic backend behavior; not a certification of every exporter version/configuration or every individual secret rule.","Default range uses a loopback-only non-forwarding proxy to avoid scanning unrelated local services.","No database connections, target probing, goroutine/heap/CPU dumps or external targets."]}
        (out/"report.json").write_text(json.dumps(report,indent=2)+"\n")
        lines=[f"PASS={report['passed']} FAIL={report['failed']} SKIP={report['skipped']}",f"Runtime: {manifest['go_version']} {manifest['os']}/{manifest['arch']}",f"Native fixtures: {len(profiles)-1} HTTP + one closed port + self-signed HTTPS + optional IPv6",""]
        lines.extend(("PASS " if r.get("passed") is True else "SKIP " if r.get("passed") is None else "FAIL ")+r["name"]+": "+"; ".join(r.get("failures",[])) for r in results)
        lines.extend(["",*report["limitations"]])
        (out/"report.txt").write_text("\n".join(lines)+"\n")
        print(f"\nPASS={report['passed']} FAIL={report['failed']} SKIP={report['skipped']}\nReport: {out/'report.txt'}",flush=True)
    raise SystemExit(1 if any(r.get("passed") is False for r in results) else 0)


if __name__ == "__main__":
    main()
