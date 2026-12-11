# Synthetic exporter lab

Run the end-to-end suite from the repository root:

```bash
python3 -B tools/exporterlab/test_cli.py --race
```

Requires Go compatible with the project's `go.mod` and Python 3.9+. Only the standard libraries are used. `--race` additionally requires a supported Go race-detector platform and C compiler. To reproduce the minimum-toolchain run:

```bash
GOTOOLCHAIN=go1.24.10 python3 -B tools/exporterlab/test_cli.py --race
```

The runner builds the actual CLI and lab, starts loopback-only HTTP fixtures, runs 50 scenarios, writes `report.json`, `report.txt` and per-case stdout/stderr logs into a temporary directory, and stops its servers. Use `--out /tmp/exporter-results` to choose the artifact directory, or `--keep-lab` to leave the fixtures running (the manifest contains their PID and ports).

Profiles cover Node, PostgreSQL, Redis, Kafka, PgBouncer, Elasticsearch, Blackbox and PVE fingerprints; real Go `expvar`/`pprof` handlers; independently protected debug routes; missing-target errors; HTML catch-all and login redirects; metrics slash aliases; OpenMetrics; self-signed HTTPS; IPv6; EOF, truncated bodies, TCP reset, timeout, oversized responses and a closed port. All credential-like values are `LAB_ONLY_*` fixtures.

The suite also exercises port/range selection, input lists, CIDR `/32`, worker limits across multiple targets, one-worker completion, SIGINT, invalid options and ANSI result colors. The default `9100-9999` range is tested through a **local non-forwarding proxy** for `exporterlab.invalid`; it does not scan unrelated local ports. Request auditing rejects supplied target parameters, `/pve` and profile dumps.

## Interactive lab

```bash
go run ./tools/exporterlab --manifest /tmp/exporter-lab.json --password=LAB_ONLY_RUNTIME
```

Read `/tmp/exporter-lab.json` for actual ports (the default block starts at 11337 and moves if occupied), then use the CLI in another terminal:

```bash
go build -o /tmp/clx .
/tmp/clx exporters 127.0.0.1 --port 11337 --timeout 0.15
```

Stop the interactive lab with Ctrl+C. Fixtures never open database connections or forward traffic. Synthetic results do not certify every real exporter version/configuration, every rule in the secret dictionary, or a platform on which the binary was only cross-compiled.
