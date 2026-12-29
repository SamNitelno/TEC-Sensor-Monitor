package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"tek-sensor-monitor/backend/internal/config"
	"tek-sensor-monitor/backend/internal/db"
	"tek-sensor-monitor/backend/internal/delivery"
	"tek-sensor-monitor/backend/internal/security"
	"tek-sensor-monitor/backend/internal/service"
	"tek-sensor-monitor/backend/internal/ws"
)

const (
	databaseRole = "tec_perf"
	databaseName = "tec_sensor_perf"
	databaseAddr = "127.0.0.1:55432"
)

var syntheticHex = regexp.MustCompile("^([0-9a-f]{2}){16,32}$")

type stand struct {
	pool    *pgxpool.Pool
	service *service.Service
	log     *slog.Logger
	version databaseVersion
}

type databaseVersion struct {
	PostgreSQL  string `json:"postgresql"`
	TimescaleDB string `json:"timescaledb"`
}

func testDatabaseURL(password string) string {
	u := url.URL{
		Scheme: "postgresql", Host: databaseAddr, Path: "/" + databaseName,
		User:     url.UserPassword(databaseRole, password),
		RawQuery: "connect_timeout=3&sslmode=disable",
	}
	return u.String()
}

func checkDatabase(ctx context.Context, pool *pgxpool.Pool, marker string) error {
	var name, role, cluster string
	err := pool.QueryRow(ctx, "SELECT current_database(), current_user, current_setting('cluster_name')").
		Scan(&name, &role, &cluster)
	if err != nil {
		return errors.New("cannot verify the isolated database")
	}
	if name != databaseName || role != databaseRole || cluster != "tec_perf_"+marker {
		return errors.New("isolated database identity mismatch")
	}
	return nil
}

func openStand(ctx context.Context, maxBatch, requestsPerSecond int) (*stand, error) {
	marker := os.Getenv("TEC_PERF_MARKER")
	password := os.Getenv("TEC_PERF_PASSWORD")
	if !syntheticHex.MatchString(marker) || len(marker) != 32 || !syntheticHex.MatchString(password) || marker == password {
		return nil, errors.New("set distinct synthetic TEC_PERF_MARKER (32 hex digits) and TEC_PERF_PASSWORD (32–64 hex digits)")
	}
	// pgx reads libpq-style variables even when the DSN overrides them. Avoid
	// inheriting credentials, service files or session settings from the host.
	for _, name := range []string{
		"PGHOST", "PGPORT", "PGDATABASE", "PGUSER", "PGPASSWORD", "PGPASSFILE",
		"PGAPPNAME", "PGCONNECT_TIMEOUT", "PGSSLMODE", "PGSSLKEY", "PGSSLCERT",
		"PGSSLCERTMODE", "PGSSLSNI", "PGSSLROOTCERT", "PGSSLPASSWORD", "PGSSLNEGOTIATION",
		"PGTARGETSESSIONATTRS", "PGSERVICE", "PGSERVICEFILE", "PGTZ", "PGOPTIONS",
		"PGMINPROTOCOLVERSION", "PGMAXPROTOCOLVERSION", "PGCHANNELBINDING", "PGREQUIREAUTH",
	} {
		if err := os.Unsetenv(name); err != nil {
			return nil, errors.New("cannot clear PostgreSQL connection overrides")
		}
	}
	dsn := testDatabaseURL(password)
	pool, err := db.Open(ctx, dsn, 8*time.Second)
	if err != nil {
		return nil, errors.New("isolated TimescaleDB is unavailable on 127.0.0.1:55432")
	}
	closeOnError := true
	defer func() {
		if closeOnError {
			pool.Close()
		}
	}()
	if err := checkDatabase(ctx, pool, marker); err != nil {
		return nil, err
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.Config{
		AppEnv: "development", JWTSecret: security.TokenURLSafe(32),
		VerificationDeliveryMode:      "test",
		IngestMaxBatchSize:            maxBatch,
		IngestRateLimit:               fmt.Sprintf("%d/second", requestsPerSecond+1),
		IngestMaxCurrentA:             1000,
		IngestMaxPowerW:               1_000_000,
		SensorOfflineThresholdSeconds: 15,
		DowntimeSmoothingSamples:      3,
		DefaultIdlePowerThresholdW:    50,
		DefaultIdleCurrentThresholdA:  0.5,
		DefaultIdleDurationSeconds:    60,
	}
	if err := db.Migrate(ctx, dsn, cfg.JWTSecret, log); err != nil {
		return nil, errors.New("production schema migrations failed on the isolated database")
	}
	var versions databaseVersion
	if err := pool.QueryRow(ctx, "SELECT current_setting('server_version'), extversion FROM pg_extension WHERE extname = 'timescaledb'").
		Scan(&versions.PostgreSQL, &versions.TimescaleDB); err != nil {
		return nil, errors.New("cannot get the PostgreSQL and TimescaleDB versions")
	}
	svc := service.New(cfg, pool, ws.NewHub(log), delivery.New(cfg, log), log)
	closeOnError = false
	return &stand{pool: pool, service: svc, log: log, version: versions}, nil
}

type sensor struct {
	id    int64
	token string
}

func (s *stand) makeSensors(ctx context.Context, count int) ([]sensor, error) {
	prefix := "perf-" + security.TokenURLSafe(9)
	sensors := make([]sensor, 0, count)
	for i := range count {
		id := fmt.Sprintf("%s-%03d", prefix, i+1)
		created, err := s.service.CreateSensor(ctx, nil, service.SensorCreateRequest{Name: id, DeviceID: id})
		if err != nil {
			return nil, errors.New("cannot provision synthetic sensors")
		}
		sensors = append(sensors, sensor{id: created.Sensor.ID, token: created.APIToken})
	}
	return sensors, nil
}
