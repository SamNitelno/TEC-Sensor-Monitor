package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"
)

const maxResponseBody = 1024

type reading struct {
	Time    time.Time `json:"ts"`
	Current float64   `json:"current_a"`
	Power   float64   `json:"power_w"`
}

type job struct {
	sensor   sensor
	readings []reading
	status   int
}

func (o options) makeJob(sensors []sensor, base time.Time, slot int, probes, replay bool) job {
	j := job{sensor: sensors[slot%len(sensors)], readings: make([]reading, o.batch), status: http.StatusAccepted}
	rng := rand.New(rand.NewPCG(o.seed, uint64(slot)))
	for i := range j.readings {
		current := float64(16+rng.IntN(128)) / 16
		if replay {
			current += 1
		}
		j.readings[i] = reading{base.Add(time.Duration(slot*o.batch+i) * time.Microsecond), current, current * 230}
	}
	if probes && slot == 0 {
		j.sensor.token = ""
		j.status = http.StatusUnauthorized
	}
	if probes && slot == 1 {
		j.readings[0].Current = -1
		j.status = http.StatusUnprocessableEntity
	}
	return j
}

func (j job) payload() ([]byte, error) {
	if len(j.readings) == 1 {
		return json.Marshal(j.readings[0])
	}
	return json.Marshal(j.readings)
}

func localClient(addr string) (*http.Client, string, error) {
	host, portText, err := net.SplitHostPort(addr)
	port, portErr := strconv.Atoi(portText)
	if err != nil || portErr != nil || host != "127.0.0.1" || port < 1 || port > 65535 {
		return nil, "", errors.New("HTTP target must be an IPv4 loopback listener with a concrete port")
	}
	dialer := &net.Dialer{Timeout: time.Second}
	transport := &http.Transport{
		DisableCompression: true, MaxResponseHeaderBytes: 2048,
		MaxIdleConnsPerHost: 16, MaxConnsPerHost: 16, IdleConnTimeout: 5 * time.Second,
		DialContext: func(ctx context.Context, _, target string) (net.Conn, error) {
			if target != addr {
				return nil, errors.New("HTTP connection to a different listener refused")
			}
			return dialer.DialContext(ctx, "tcp4", addr)
		},
	}
	return &http.Client{
		Transport: transport, Timeout: time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, "http://" + addr + ingestPath, nil
}

type outcome struct {
	job          job
	status       int
	failure      string
	latency      time.Duration
	requestBytes int
	bodyBytes    int
}

func send(ctx context.Context, client *http.Client, endpoint string, j job, payload []byte) (o outcome) {
	o.job, o.requestBytes = j, len(payload)
	start := time.Now()
	defer func() { o.latency = time.Since(start) }()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		o.failure = "request"
		return o
	}
	req.GetBody = nil // A used connection failing before a write must not reissue the job.
	req.Header.Set("Content-Type", "application/json")
	if j.sensor.token != "" {
		req.Header.Set("X-Device-Token", j.sensor.token)
	}
	res, err := client.Do(req)
	if err != nil {
		o.failure = transportFailure(err)
		return o
	}
	defer res.Body.Close()
	o.status = res.StatusCode
	body, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBody+1))
	o.bodyBytes = len(body)
	switch {
	case err != nil:
		o.failure = transportFailure(err)
	case len(body) > maxResponseBody:
		o.failure = "response_too_large"
	case o.status >= 500:
		o.failure = "http_5xx"
	case o.status == http.StatusTooManyRequests:
		o.failure = "http_429"
	case o.status != j.status:
		o.failure = "unexpected_http_status"
	case o.status == http.StatusAccepted:
		var reply struct {
			Accepted int `json:"accepted"`
		}
		if json.Unmarshal(body, &reply) != nil || reply.Accepted != len(j.readings) {
			o.failure = "invalid_ack"
		}
	}
	return o
}

func transportFailure(err error) string {
	var netErr net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	default:
		return "transport"
	}
}

type phaseReport struct {
	Name              string         `json:"phase"`
	DurationSeconds   float64        `json:"target_duration_seconds"`
	ElapsedSeconds    float64        `json:"elapsed_seconds"`
	TargetRPS         int            `json:"target_rps"`
	ActualRPS         float64        `json:"actual_rps"`
	TargetReadings    int            `json:"target_readings_per_second"`
	Planned           int            `json:"planned_requests"`
	Requests          int            `json:"requests"`
	Skipped           int            `json:"skipped_iterations"`
	Statuses          map[int]int    `json:"http_statuses"`
	ExpectedRefusals  map[int]int    `json:"expected_refusals"`
	Errors            map[string]int `json:"errors"`
	Accepted          int            `json:"accepted_readings"`
	LatencySamples    int            `json:"latency_samples"`
	Latency           *percentiles   `json:"response_ms"`
	RequestBytes      int            `json:"request_body_bytes"`
	ResponseBytes     int            `json:"response_body_bytes"`
	TelemetryBaseUTC  time.Time      `json:"telemetry_base_utc"`
	StopReason        string         `json:"stop_reason,omitempty"`
	VerificationError string         `json:"verification_error,omitempty"`
	Database          *dbCheck       `json:"database_check,omitempty"`
}

type percentiles struct {
	P50 float64 `json:"p50"`
	P95 float64 `json:"p95"`
	P99 float64 `json:"p99"`
}

func responsePercentiles(times []time.Duration) *percentiles {
	if len(times) == 0 {
		return nil
	}
	slices.Sort(times)
	rank := func(p int) float64 {
		index := (p*len(times)+99)/100 - 1
		return float64(times[index]) / float64(time.Millisecond)
	}
	return &percentiles{rank(50), rank(95), rank(99)}
}

func slots(duration time.Duration, rps int) int {
	return int(duration * time.Duration(rps) / time.Second)
}

func (o options) load(parent context.Context, client *http.Client, endpoint string, sensors []sensor,
	duration time.Duration, base time.Time, probes, replay bool, budget *int,
) (phaseReport, map[readingKey]reading) {
	planned := slots(duration, o.rps)
	// Round the interval up so dispatches cannot exceed the configured rate.
	rate := time.Duration(o.rps)
	period := (time.Second + rate - 1) / rate
	start := time.Now()
	deadline := start.Add(duration)
	window, stopWindow := context.WithDeadline(parent, deadline)
	defer stopWindow()
	ctx, stop := context.WithCancelCause(window)
	defer stop(nil)
	available := make(chan struct{}, o.concurrency)
	var workers sync.WaitGroup
	var mu sync.Mutex
	results := make([]outcome, 0, planned)
	failures, consecutive := 0, 0
	var notBefore time.Time
	timer := time.NewTimer(0)
	defer timer.Stop()
schedule:
	for slot := 0; slot < planned; slot++ {
		at := start.Add(time.Duration(slot) * period)
		if at.Before(notBefore) {
			at = notBefore
		}
		if !at.Before(deadline) {
			break
		}
		timer.Reset(time.Until(at))
		select {
		case <-ctx.Done():
			break schedule
		case <-timer.C:
		}
		now := time.Now()
		if ctx.Err() != nil || !now.Before(deadline) {
			break
		}
		slot = max(slot, int(now.Sub(start)/period))
		if slot >= planned {
			break
		}
		select {
		case available <- struct{}{}:
		default:
			continue
		}
		j := o.makeJob(sensors, base, slot, probes, replay)
		payload, err := j.payload()
		if err != nil {
			<-available
			stop(errors.New("cannot encode telemetry"))
			break
		}
		// Reserve the largest response we can read, including the overflow byte.
		reserved := len(payload) + maxResponseBody + 1
		if reserved > *budget {
			<-available
			stop(errors.New("HTTP body budget reached"))
			break
		}
		*budget -= reserved
		notBefore = time.Now().Add(period)
		workers.Go(func() {
			defer func() { <-available }()
			res := send(ctx, client, endpoint, j, payload)
			mu.Lock()
			defer mu.Unlock()
			results = append(results, res)
			if res.failure == "" {
				consecutive = 0
				return
			}
			failures++
			consecutive++
			if res.failure == "timeout" {
				stop(errors.New("request timeout"))
			} else if consecutive >= 3 || (len(results) >= 10 && failures*10 >= len(results)) {
				stop(errors.New("unexpected error threshold reached"))
			}
		})
	}
	workers.Wait()
	// Keep the full steady window as the denominator, even after the last slot.
	<-ctx.Done()
	elapsed := time.Since(start)
	if elapsed > duration {
		elapsed = duration
	}
	report := phaseReport{
		DurationSeconds: duration.Seconds(), ElapsedSeconds: elapsed.Seconds(),
		TargetRPS: o.rps, TargetReadings: o.rps * o.batch,
		Planned: planned, Requests: len(results), Skipped: planned - len(results),
		ActualRPS: float64(len(results)) / elapsed.Seconds(), TelemetryBaseUTC: base,
		Statuses: map[int]int{}, ExpectedRefusals: map[int]int{}, Errors: map[string]int{},
	}
	if parent.Err() != nil {
		report.StopReason = "interrupted or run time budget reached"
	} else if cause := context.Cause(ctx); !errors.Is(cause, context.DeadlineExceeded) {
		report.StopReason = cause.Error()
	}
	expected := make(map[readingKey]reading)
	var latencies []time.Duration
	for _, result := range results {
		report.record(result, expected, &latencies)
	}
	if report.Errors["timeout"] > 0 && report.StopReason == "" {
		report.StopReason = "request exceeded the phase deadline"
	}
	if replay {
		// A fully reconciled prime has all planned keys. Check changed values
		// for skipped replay slots too, so unchanged rows cannot pass as updates.
		for slot := range planned {
			addReadings(expected, o.makeJob(sensors, base, slot, false, true))
		}
	}
	report.LatencySamples = len(latencies)
	report.Latency = responsePercentiles(latencies)
	return report, expected
}

func (r *phaseReport) record(res outcome, expected map[readingKey]reading, times *[]time.Duration) {
	r.RequestBytes += res.requestBytes
	r.ResponseBytes += res.bodyBytes
	if res.status != 0 {
		r.Statuses[res.status]++
	}
	if res.job.status == http.StatusAccepted {
		addReadings(expected, res.job)
	}
	switch {
	case res.failure != "":
		r.Errors[res.failure]++
	case res.job.status != http.StatusAccepted:
		r.ExpectedRefusals[res.status]++
	default:
		r.Accepted += len(res.job.readings)
		*times = append(*times, res.latency)
	}
}

func selfTest(out io.Writer) error {
	o := options{seed: 42, batch: 2}
	sensors := []sensor{{id: 1, token: "synthetic"}}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a := o.makeJob(sensors, base, 0, false, false)
	b := o.makeJob(sensors, base, 0, false, false)
	c := o.makeJob(sensors, base, 0, false, true)
	if !slices.Equal(a.readings, b.readings) || a.readings[0].Time.Equal(a.readings[1].Time) ||
		!a.readings[0].Time.Equal(c.readings[0].Time) || a.readings[0].Current == c.readings[0].Current {
		return errors.New("self-test: deterministic readings or replay contract failed")
	}
	if _, _, err := localClient("192.0.2.1:8000"); err == nil {
		return errors.New("self-test: external HTTP target accepted")
	}
	_, err := fmt.Fprintln(out, "self-test passed: seed, unique timestamps, replay values and loopback target guard")
	return err
}
