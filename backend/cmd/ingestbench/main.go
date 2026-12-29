// Command ingestbench measures the HTTP ingest handler on an isolated local stand.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"time"

	"tek-sensor-monitor/backend/internal/httpapi"
)

const ingestPath = "/api/v1/ingest"

var buildRevision = "unknown"

type options struct {
	scenario    string
	seed        uint64
	sensors     int
	rps         int
	batch       int
	duration    time.Duration
	warmup      time.Duration
	concurrency int
	bodyBudget  int
	dedicated   bool
	selfTest    bool
}

func parseOptions(args []string, out io.Writer) (options, error) {
	var o options
	fs := flag.NewFlagSet("ingestbench", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.scenario, "scenario", "smoke", "smoke, steady or replay")
	fs.Uint64Var(&o.seed, "seed", 20261229, "seed for telemetry values")
	fs.IntVar(&o.sensors, "sensors", 3, "number of synthetic sensors")
	fs.IntVar(&o.rps, "rps", 5, "target HTTP requests per second across all sensors")
	fs.IntVar(&o.batch, "batch", 1, "readings per request")
	fs.DurationVar(&o.duration, "duration", 12*time.Second, "duration per measured phase")
	fs.DurationVar(&o.warmup, "warmup", 0, "warmup duration on the dedicated stand")
	fs.IntVar(&o.concurrency, "concurrency", 2, "maximum simultaneous requests")
	fs.IntVar(&o.bodyBudget, "max-body-bytes", 256<<10, "combined HTTP body budget across all phases")
	fs.BoolVar(&o.dedicated, "dedicated", false, "enable steady and replay on a dedicated stand")
	fs.BoolVar(&o.selfTest, "self-test", false, "check generator determinism and loopback guards without a database")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fs.SetOutput(out)
			fs.PrintDefaults()
			return o, flag.ErrHelp
		}
		return o, errors.New("invalid arguments (use -h)")
	}
	if fs.NArg() != 0 {
		return o, errors.New("unexpected positional arguments")
	}
	return o, o.validate()
}

func (o options) validate() error {
	if o.scenario != "smoke" && o.scenario != "steady" && o.scenario != "replay" {
		return errors.New("scenario must be smoke, steady or replay")
	}
	if o.sensors < 1 || o.sensors > 128 || o.rps < 1 || o.rps > 100 ||
		o.batch < 1 || o.batch > 100 || o.concurrency < 1 || o.concurrency > 16 {
		return errors.New("limits: 1–128 sensors, 1–100 RPS, batch 1–100, concurrency 1–16")
	}
	if o.duration < time.Second || o.duration > 90*time.Second || o.warmup < 0 || o.warmup > 30*time.Second {
		return errors.New("duration must be 1–90s and warmup 0–30s")
	}
	if o.bodyBudget < 1 || o.bodyBudget > 8<<20 {
		return errors.New("HTTP body budget must be between 1 byte and 8 MiB")
	}
	if o.scenario == "smoke" {
		if o.sensors > 10 || o.rps > 5 || o.duration > 15*time.Second || o.batch > 5 ||
			o.concurrency > 4 || o.warmup != 0 || o.bodyBudget > 256<<10 || slots(o.duration, o.rps) < 3 {
			return errors.New("smoke requires at least 3 slots, at most 5 RPS for 15s, batch 5, concurrency 4, 10 sensors and 256 KiB; no warmup")
		}
		return nil
	}
	if !o.dedicated {
		return errors.New("steady and replay require -dedicated")
	}
	total := o.duration + o.warmup
	if o.scenario == "replay" {
		total += o.duration
	}
	if total > 180*time.Second || slots(total, o.rps)*o.batch > 100_000 {
		return errors.New("combined phases exceed 180 seconds or 100,000 attempted readings")
	}
	return nil
}

type runReport struct {
	Revision    string          `json:"revision"`
	GoVersion   string          `json:"go_version"`
	Platform    string          `json:"platform"`
	GoMaxProcs  int             `json:"gomaxprocs"`
	Database    databaseVersion `json:"database"`
	Scenario    string          `json:"scenario"`
	Seed        uint64          `json:"seed"`
	Sensors     int             `json:"sensors"`
	Batch       int             `json:"batch"`
	Concurrency int             `json:"concurrency"`
	BodyBudget  int             `json:"max_http_body_bytes"`
	Phases      []phaseReport   `json:"phases"`
	Passed      bool            `json:"passed"`
}

func (o options) run(ctx context.Context, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 230*time.Second)
	defer cancel()
	setup, done := context.WithTimeout(ctx, 25*time.Second)
	defer done()
	s, err := openStand(setup, 100, o.rps)
	if err != nil {
		return err
	}
	defer s.pool.Close()
	sensors, err := s.makeSensors(setup, o.sensors)
	if err != nil {
		return err
	}
	var warmSensors []sensor
	if o.warmup > 0 {
		warmSensors, err = s.makeSensors(setup, o.sensors)
		if err != nil {
			return err
		}
	}
	done()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return errors.New("cannot start the isolated loopback HTTP listener")
	}
	defer listener.Close()
	client, endpoint, err := localClient(listener.Addr().String())
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	server := &http.Server{
		Handler: httpapi.New(s.service, s.log), MaxHeaderBytes: 2048,
		ReadHeaderTimeout: time.Second, ReadTimeout: 2 * time.Second, IdleTimeout: 5 * time.Second,
	}
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		_ = server.Serve(listener)
	}()
	defer func() {
		_ = server.Close()
		<-exited
	}()

	report := runReport{
		Revision: buildRevision, GoVersion: runtime.Version(), Platform: runtime.GOOS + "/" + runtime.GOARCH,
		GoMaxProcs: runtime.GOMAXPROCS(0), Database: s.version, Scenario: o.scenario,
		Seed: o.seed, Sensors: o.sensors, Batch: o.batch, Concurrency: o.concurrency,
		BodyBudget: o.bodyBudget,
	}
	budget := o.bodyBudget
	base := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Minute)
	measure := func(name string, phaseSensors []sensor, duration time.Duration, probes, replay bool) bool {
		r, expected := o.load(ctx, client, endpoint, phaseSensors, duration, base, probes, replay, &budget)
		r.Name = name
		if r.StopReason != "" {
			shutdown, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			_ = server.Shutdown(shutdown)
			stop()
		}
		check, err := s.verify(ctx, phaseSensors, expected, r.ElapsedSeconds, replay)
		if err != nil {
			r.VerificationError = "database reconciliation failed"
		} else {
			r.Database = &check
		}
		report.Phases = append(report.Phases, r)
		return err == nil && r.StopReason == "" && len(r.Errors) == 0 &&
			r.Skipped == 0 && check.Missing == 0 && check.Unexpected == 0 && check.Mismatched == 0
	}
	report.Passed = true
	if o.warmup > 0 {
		report.Passed = measure("warmup", warmSensors, o.warmup, false, false)
	}
	if report.Passed && o.scenario == "replay" {
		report.Passed = measure("prime", sensors, o.duration, false, false)
	}
	if report.Passed {
		report.Passed = measure(o.scenario, sensors, o.duration, o.scenario == "smoke", o.scenario == "replay")
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	if err := enc.Encode(report); err != nil {
		return errors.New("cannot write the aggregate JSON report")
	}
	if !report.Passed {
		return errors.New("run did not pass; see aggregate JSON for results")
	}
	return nil
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	o, err := parseOptions(os.Args[1:], os.Stdout)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err == nil {
		if o.selfTest {
			err = selfTest(os.Stdout)
		} else {
			err = o.run(ctx, os.Stdout)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
