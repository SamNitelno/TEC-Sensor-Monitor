# Воспроизведение HTTP-эксперимента

[Путь записи и сценарии](scenarios.md) · [Результат живого smoke](results.md)

## Короткий smoke

Подготовьте отдельную TimescaleDB с ролью `tec_perf` и БД `tec_sensor_perf` на `127.0.0.1:55432`, как в примере для Linux ниже. Параметр PostgreSQL `cluster_name` должен иметь вид `tec_perf_<случайная метка>`. Перед миграциями генератор сверяет кластер, БД и роль. Метка и пароль задаются в `TEC_PERF_MARKER` и `TEC_PERF_PASSWORD`. Они используются только для синтетического стенда.

Запустите собранный `ingestbench` с этими параметрами. В PowerShell используйте `.\.work\ingestbench.exe`, если бинарник собран в локальном каталоге `.work`.

```bash
.work/performance/ingestbench -self-test
.work/performance/ingestbench -scenario smoke -seed 20261229 \
  -sensors 3 -rps 5 -batch 5 -duration 12s -concurrency 2 \
  > .work/performance/smoke.json
```

Общий лимит smoke — 5 запросов/с и 15 секунд. Два контрольных запроса занимают обычные слоты расписания. Первый проверяет `401` без токена, второй — `422` при отрицательном `current_a` и действительном токене датчика. Клиент подключается только к выбранному им loopback-слушателю, отключает прокси и не следует редиректам.

### Повтор на подготовленном Windows-кластере

В PowerShell из корня проекта этот блок использует уже созданные `.work/native-timescale/data` и `.work/ingestbench.exe`. В каталоге находятся переносимые PostgreSQL 16.16 и TimescaleDB 2.32.1, отдельная БД `tec_sensor_perf` и файл синтетического пароля. `pg_ctl` запускает PostgreSQL с пониженными правами и останавливает его после smoke.

```powershell
$native = (Resolve-Path '.work/native-timescale').Path
$bench = (Resolve-Path '.work/ingestbench.exe').Path
$result = Join-Path (Resolve-Path '.work').Path 'smoke-repeat.json'
$ctl = Join-Path $native 'portable/pgsql/bin/pg_ctl.exe'
if (Test-Path -LiteralPath (Join-Path $native 'data/postmaster.pid')) {
    throw 'The benchmark cluster is already running.'
}
$env:TEC_PERF_MARKER = [Security.Cryptography.RandomNumberGenerator]::GetHexString(32, $true)
$env:TEC_PERF_PASSWORD = [IO.File]::ReadAllText((Join-Path $native 'synthetic-db-password')).Trim()
$env:GOMAXPROCS = '2'
$env:GOMEMLIMIT = '512MiB'
$pgopts = "-p 55432 -h 127.0.0.1 -c cluster_name=tec_perf_$env:TEC_PERF_MARKER -c shared_preload_libraries=timescaledb -c timescaledb.telemetry_level=off -c shared_buffers=64MB -c max_connections=30 -c work_mem=2MB -c maintenance_work_mem=32MB -c max_parallel_workers=0 -c timezone=UTC -c log_timezone=UTC"
try {
    $startArgs = @('-D', 'data', '-l', 'postgres-run.log', '-o', ('"' + $pgopts + '"'), '-w', '-t', '10', 'start')
    $start = Start-Process $ctl -ArgumentList $startArgs -WorkingDirectory $native -WindowStyle Hidden -PassThru
    if (-not $start.WaitForExit(13000) -or $start.ExitCode -ne 0) { throw 'PostgreSQL start failed.' }
    & $bench -scenario smoke -seed 20261229 -sensors 3 -rps 5 -batch 5 -duration 12s -concurrency 2 > $result
    if ($LASTEXITCODE -ne 0) { throw 'Smoke failed. See its aggregate JSON.' }
} finally {
    if (Test-Path -LiteralPath (Join-Path $native 'data/postmaster.pid')) {
        $stop = Start-Process $ctl -ArgumentList '-D data -m fast -w -t 10 stop' -WorkingDirectory $native -WindowStyle Hidden -PassThru
        if (-not $stop.WaitForExit(13000) -or $stop.ExitCode -ne 0) { throw 'PostgreSQL stop failed.' }
    }
}
```

Публичные пакеты, использованные для этого стенда. [Go 1.27.1](https://go.dev/dl/) · [Архивы PostgreSQL](https://www.enterprisedb.com/download-postgresql-binaries) · [TimescaleDB 2.32.1](https://github.com/timescale/timescaledb/releases/tag/2.32.1)

## Выделенный Linux-стенд

Требуются Go 1.27 или новее, Docker Compose с собственным демоном на выделенном стенде, Python 3.10+ и пользовательский systemd с доступными контроллерами CPU и памяти. Команды запускаются из корня проекта. Подкаталог `.work` должен физически находиться в проекте.

```bash
set -euo pipefail
umask 077
mkdir -p .work/performance/telemetry .work/tmp
work="$PWD/.work"
export GOENV=off GOWORK=off GOTOOLCHAIN=local CGO_ENABLED=0
export GOFLAGS='-mod=readonly -buildvcs=false'
export GOPATH="$work/gopath" GOMODCACHE="$work/gomodcache" GOCACHE="$work/gocache"
export TMPDIR="$work/tmp" TMP="$work/tmp" TEMP="$work/tmp" GOTMPDIR="$work/tmp"
export TEST_TELEMETRY_DIR="$work/performance/telemetry"
printf 'off\n' > "$TEST_TELEMETRY_DIR/mode"
revision="$(GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL="$work/empty-git-config" \
  git --git-dir=.git --work-tree=. rev-parse --verify HEAD)"
go -C backend test ./...
go -C backend build -trimpath \
  -ldflags "-X main.buildRevision=$revision" \
  -o "$work/performance/ingestbench" ./cmd/ingestbench

stand_dir="$(mktemp -d "$work/performance/stand.XXXXXX")"
export TEC_PERF_MARKER="$(openssl rand -hex 16)"
export TEC_PERF_PASSWORD="$(openssl rand -hex 24)"
export TEC_PERF_DATA="$stand_dir/db"
mkdir "$TEC_PERF_DATA"
: > "$stand_dir/compose.env"
compose=(docker --host unix:///var/run/docker.sock compose --env-file "$stand_dir/compose.env" \
  -p "tec-perf-$(date +%s)" -f docs/performance/compose.yml)
trap '"${compose[@]}" down' EXIT
"${compose[@]}" up -d --wait --wait-timeout 60 timescale

python3 -B docs/performance/suite.py --dedicated
"${compose[@]}" down
trap - EXIT
```

Для одного smoke вместо `suite.py --dedicated` используйте команду из предыдущего раздела. Скрипт матрицы создаёт новый каталог `.work/performance/trials-*` с JSON каждого прогона и `summary.md`. Любую сводку из уже записанного набора можно построить повторно с `python3 -B docs/performance/suite.py --summarize .work/performance/trials-ИМЯ`.

| Целевые замеры/с | RPS при пакете из 1 | RPS при пакете из 5 | Повторы |
|---:|---:|---:|---:|
| 10 | 10 | 2 | 3 пары |
| 25 | 25 | 5 | 3 пары |
| 50 | 50 | 10 | 3 пары |

У каждого прогона 10 секунд прогрева на отдельных синтетических датчиках и 30 секунд измерения. Внутри пары одинаковые seed, число датчиков, лимит одновременности и скорость поступления замеров. Порядок одиночных и пакетных запросов меняется между повторами. БД остаётся запущенной в течение матрицы. Каждый запуск получает свои идентификаторы датчиков. В конце отдельный replay при 5 RPS и пакете из 5 замеров сначала сохраняет ключи и проверяет их, затем повторяет их с изменёнными значениями. Успешный replay сохраняет исходное число ключей и подтверждает новые значения каждого замера.

TimescaleDB ограничена одним ядром и 512 МиБ. Сервис вместе с генератором ограничен одним ядром, 256 МиБ и 100 секундами на запуск через systemd. Скрипт останавливает матрицу после ошибки любого прогона и ограничивает её 25 минутами. На один запуск отведены 3 МиБ на тела HTTP-запросов и ответов вместе. Лимит резервируется перед отправкой и включает максимальный читаемый размер ответа. Заголовки и обмен с PostgreSQL в счётчик тел не входят, оба соединения привязаны к loopback. Нагрузочный клиент останавливает подачу при первом тайм-ауте, трёх последовательных неожиданных ошибках или доле неожиданных ошибок от 10% после минимум 10 ответов.

## Как читать результаты

- Фактический RPS — начатые запросы, включая контрольные отказы, за длительность окна. Пропущенный слот не ставится в очередь и не догоняется следующим всплеском.
- Задержка считается от начала отправки клиентом до чтения HTTP-ответа. `p50`, `p95` и `p99` используют метод ближайшего ранга только по корректным `202`. Сводка показывает диапазон соответствующих перцентилей отдельных повторов.
- После окна сверка читает все строки только датчиков этой фазы. Сопоставляются ключи `(sensor_id, time)` и значения `current_a` / `power_w`. Для replay `new_unique_keys_per_second` ожидается равным нулю, а число совпавших изменённых значений — числу ключей, записанных при подготовительной отправке.
- При сравнении одиночного и пакетного режима используйте пары с одинаковым целевым числом замеров/с. Смотрите сохранённые ключи/с, фактический RPS, оба хвостовых перцентиля, ошибки и пропуски каждого повтора.

Параметры образа и ограничения запуска сверены с документацией. [Образ TimescaleDB](https://hub.docker.com/r/timescale/timescaledb/tags?page=2) · [Настройки контейнера](https://github.com/timescale/timescaledb-docker) · [systemd scope](https://www.freedesktop.org/software/systemd/man/latest/systemd.scope.html)
