"""Run the dedicated ingest matrix and summarize the aggregate JSON files."""

import argparse
import collections
import json
import os
from pathlib import Path
import subprocess
import tempfile
import time


def run_suite(work):
    bench = work / "ingestbench"
    if not bench.is_file() or bench.is_symlink():
        raise SystemExit("Build .work/performance/ingestbench first.")
    if not all(os.getenv(key) for key in ("TEC_PERF_PASSWORD", "TEC_PERF_MARKER")):
        raise SystemExit("Start the isolated database and export its synthetic credentials.")

    folder = Path(tempfile.mkdtemp(prefix="trials-", dir=work))
    print(folder.relative_to(Path.cwd()), flush=True)
    deadline = time.monotonic() + 25 * 60

    def trial(name, scenario, rps, batch, duration, warmup):
        remaining = int(deadline - time.monotonic())
        if remaining <= 0:
            raise SystemExit("Suite stopped at the 25-minute limit.")
        scope_limit = min(100, remaining)
        command = [
            "systemd-run", "--user", "--scope", "--quiet",
            "-p", "CPUQuota=100%", "-p", "MemoryMax=256M",
            "-p", f"RuntimeMaxSec={scope_limit}s",
            "env", "GOMAXPROCS=1", "GOMEMLIMIT=192MiB", str(bench),
            "-dedicated", "-scenario", scenario, "-seed", "20261229",
            "-sensors", "6", "-rps", str(rps), "-batch", str(batch),
            "-duration", duration, "-warmup", warmup, "-concurrency", "4",
            "-max-body-bytes", str(3 * 1024 * 1024),
        ]
        with (folder / f"{name}.json").open("x", encoding="utf-8") as result:
            try:
                status = subprocess.run(command, stdout=result, timeout=scope_limit + 5)
            except subprocess.TimeoutExpired as exc:
                raise SystemExit(f"{name} hit the run time limit.") from exc
        if status.returncode:
            raise SystemExit(f"Stopped after {name}. See its JSON if the process wrote a report.")

    for offered in (10, 25, 50):
        for repeat in range(1, 4):
            for batch in ((1, 5) if repeat % 2 else (5, 1)):
                trial(f"steady-{offered:02}-{batch}-{repeat}", "steady", offered // batch, batch, "30s", "10s")
    trial("replay", "replay", 5, 5, "15s", "5s")
    with (folder / "summary.md").open("x", encoding="utf-8") as summary:
        print(summarize(folder), file=summary)


def summarize(folder):
    reports = []
    for file in sorted(folder.glob("*.json")):
        if file.is_symlink():
            raise SystemExit("Reports must be regular files inside the result directory.")
        try:
            reports.append((file.stem, json.loads(file.read_text(encoding="utf-8"))))
        except (ValueError, OSError):
            raise SystemExit(f"Invalid or incomplete result in {file.name}.") from None
    if not reports:
        raise SystemExit("No JSON reports found.")

    lines = [
        "# Сводка HTTP ingest",
        "",
        "| Прогон / фаза | Зам./с цель | Пакет | Секунд | RPS цель / факт | Запросы | Новых ключей/с | p50 / p95 / p99, мс | Отказы по плану | Ошибки | Пропуски | Нет / лишние / неверные в БД |",
        "|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|",
    ]
    groups = collections.defaultdict(list)
    configurations = set()
    for name, run in reports:
        db = run["database"]
        configuration = (
            run["revision"], run["go_version"], run["platform"], run["gomaxprocs"],
            db["postgresql"], db["timescaledb"], run["seed"], run["sensors"],
            run["concurrency"], run["max_http_body_bytes"],
        )
        configurations.add(configuration)
        for phase in run["phases"]:
            lat = phase["response_ms"]
            pct = " / ".join(f"{lat[key]:.2f}" for key in ("p50", "p95", "p99")) if lat else "—"
            check = phase.get("database_check")
            uniques = f'{check["new_unique_keys_per_second"]:.2f}' if check else "—"
            differences = " / ".join(str(check[key]) for key in ("missing_keys", "unexpected_keys", "mismatched_values")) if check else "—"
            errors = sum(phase["errors"].values())
            refusals = sum(phase["expected_refusals"].values())
            lines.append(
                f'| {name} / {phase["phase"]} | {phase["target_readings_per_second"]} | {run["batch"]} | '
                f'{phase["elapsed_seconds"]:.2f} | {phase["target_rps"]} / {phase["actual_rps"]:.2f} | '
                f'{phase["requests"]} | {uniques} | {pct} | {refusals} | {errors} | '
                f'{phase["skipped_iterations"]} | {differences} |'
            )
            if run["passed"] and phase["phase"] == "steady" and lat and check:
                key = (configuration, run["batch"], phase["target_readings_per_second"], phase["target_duration_seconds"])
                groups[key].append((phase["actual_rps"], check["new_unique_keys_per_second"], lat["p50"], lat["p95"], lat["p99"]))

    for revision, go, platform, procs, pg, ts, seed, sensors, concurrency, budget in sorted(configurations):
        lines += [
            "",
            f"- Код {revision}, {go}, {platform}, GOMAXPROCS={procs}, PostgreSQL {pg}, TimescaleDB {ts}. "
            f"Seed {seed}, датчиков {sensors}, одновременность {concurrency}, бюджет HTTP-тел {budget} байт.",
        ]
    if groups:
        lines += [
            "",
            "## Разброс успешных повторов",
            "",
            "| Код / PostgreSQL / TimescaleDB | Зам./с цель | Пакет | Секунд | Повторы | RPS | Новых ключей/с | p50, мс | p95, мс | p99, мс |",
            "|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|",
        ]
        for (config, batch, offered, duration), rows in sorted(groups.items()):
            bounds = [f"{min(values):.2f}–{max(values):.2f}" for values in zip(*rows)]
            tag = f"{config[0][:12]} / {config[4]} / {config[5]}"
            lines.append(f"| {tag} | {offered} | {batch} | {duration:g} | {len(rows)} | " + " | ".join(bounds) + " |")
    return "\n".join(lines)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--dedicated", action="store_true", help="run on the dedicated Linux stand")
    mode.add_argument("--summarize", type=Path, help="directory with reports inside .work")
    args = parser.parse_args()
    root = Path.cwd()
    work = root / ".work"
    if work.is_symlink() or not (root / "backend" / "go.mod").is_file():
        raise SystemExit("Run in the project root with a local .work directory.")
    if args.dedicated:
        performance = work / "performance"
        if performance.is_symlink():
            raise SystemExit("The result directory must stay inside the project.")
        run_suite(performance)
    else:
        folder = args.summarize.resolve()
        if not folder.is_relative_to(work) or not folder.is_dir():
            raise SystemExit("The results must be in a directory under .work.")
        print(summarize(folder))


if __name__ == "__main__":
    main()
