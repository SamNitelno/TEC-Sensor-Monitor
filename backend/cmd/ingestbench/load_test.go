package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOptionsRejectUnsafeRuns(t *testing.T) {
	tests := [][]string{
		{"-rps", "6"}, {"-duration", "16s"}, {"-batch", "6"}, {"-concurrency", "5"},
		{"-warmup", "1s"}, {"-scenario", "replay"}, {"-scenario", "steady"},
		{"-scenario", "steady", "-dedicated", "-duration", "90s", "-rps", "100", "-batch", "100"},
		{"-scenario", "replay", "-dedicated", "-duration", "90s", "-warmup", "30s"},
		{"-target", "http://192.0.2.1:8000"},
	}
	for _, args := range tests {
		if _, err := parseOptions(args, io.Discard); err == nil {
			t.Errorf("accepted unsafe parameters %v", args)
		}
	}
	if _, err := parseOptions([]string{"-scenario", "steady", "-dedicated", "-rps", "50", "-warmup", "5s"}, io.Discard); err != nil {
		t.Fatal(err)
	}
}

func TestGeneratorAndReplay(t *testing.T) {
	if err := selfTest(io.Discard); err != nil {
		t.Fatal(err)
	}
	sensors := []sensor{{id: 11, token: "first"}, {id: 12, token: "second"}}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	o := options{seed: 7, batch: 3}
	a := o.makeJob(sensors, base, 1, false, false)
	if a.sensor.id != 12 || len(a.readings) != 3 {
		t.Fatalf("unexpected sensor assignment or batch size")
	}
	o.seed++
	b := o.makeJob(sensors, base, 1, false, false)
	if slices.Equal(a.readings, b.readings) {
		t.Fatal("changing the seed did not change the payload")
	}
	body, err := a.payload()
	if err != nil || len(body) == 0 || body[0] != '[' {
		t.Fatal("batch should encode as a JSON array")
	}
	o.batch = 1
	body, err = o.makeJob(sensors, base, 1, false, false).payload()
	if err != nil || len(body) == 0 || body[0] != '{' {
		t.Fatal("single reading should encode as a JSON object")
	}
	for slot, status := range []int{401, 422, 202} {
		j := o.makeJob(sensors, base, slot, true, false)
		if j.status != status || (slot == 0 && j.sensor.token != "") || (slot == 1 && j.readings[0].Current >= 0) {
			t.Fatalf("incorrect control request at slot %d", slot)
		}
	}
}

func TestLocalClientRejectsExternalAddressesAndRedirects(t *testing.T) {
	for _, addr := range []string{"localhost:8000", "[::1]:8000", "127.0.0.2:8000", "192.0.2.1:8000", "127.0.0.1:0"} {
		if _, _, err := localClient(addr); err == nil {
			t.Errorf("accepted %q", addr)
		}
	}
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		hits.Add(1)
	}))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != ingestPath {
			t.Error("request did not use the fixed ingest route")
		}
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	client, endpoint, err := localClient(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	j := job{status: http.StatusAccepted}
	res := send(t.Context(), client, endpoint, j, []byte("{}"))
	if res.status != http.StatusTemporaryRedirect || res.failure != "unexpected_http_status" || hits.Load() != 0 {
		t.Fatal("redirect should be recorded without visiting its destination")
	}
	if _, err := client.Get(target.URL); err == nil || hits.Load() != 0 {
		t.Fatal("transport connected to a different listener")
	}
	dsn, err := url.Parse(testDatabaseURL("synthetic"))
	if err != nil || dsn.Host != "127.0.0.1:55432" || dsn.Path != "/tec_sensor_perf" || dsn.User.Username() != "tec_perf" {
		t.Fatal("database must use the dedicated role, database and loopback port")
	}
}

func TestLoadCountsResultsAndExpectedRefusals(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("X-Device-Token") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if strings.Contains(string(body), `"current_a":-1`) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"accepted":1}`)
	}))
	defer srv.Close()
	client, endpoint, err := localClient(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	o := options{seed: 9, batch: 1, rps: 4, concurrency: 1}
	budget := 8 << 10
	sensors := []sensor{{id: 1, token: "fixture-token"}}
	base := time.Now().Truncate(time.Microsecond)
	report, expected := o.load(t.Context(), client, endpoint, sensors, time.Second, base, true, false, &budget)
	if calls.Load() != 4 || report.Requests != 4 || report.Skipped != 0 || report.Accepted != 2 ||
		report.ExpectedRefusals[401] != 1 || report.ExpectedRefusals[422] != 1 || len(report.Errors) != 0 ||
		len(expected) != 2 || report.LatencySamples != 2 {
		t.Fatalf("incorrect phase metrics: %+v", report)
	}
	budget = 1
	report, _ = o.load(t.Context(), client, endpoint, sensors, time.Second, base, false, false, &budget)
	if report.Requests != 0 || report.Skipped != 4 || report.StopReason != "HTTP body budget reached" {
		t.Fatalf("did not stop at the body budget: %+v", report)
	}
}

func TestTimeoutAndPercentiles(t *testing.T) {
	if transportFailure(context.DeadlineExceeded) != "timeout" ||
		transportFailure(context.Canceled) != "canceled" || transportFailure(errors.New("failed")) != "transport" {
		t.Fatal("incorrect transport error classification")
	}
	times := []time.Duration{5 * time.Millisecond, time.Millisecond, 3 * time.Millisecond, 2 * time.Millisecond, 4 * time.Millisecond}
	assert := responsePercentiles(times)
	if *assert != (percentiles{P50: 3, P95: 5, P99: 5}) || responsePercentiles(nil) != nil {
		t.Fatalf("incorrect nearest-rank percentiles: %+v", assert)
	}
}

func TestLoadStopsOnErrorsAndTimeouts(t *testing.T) {
	tests := []struct {
		name, failure string
		delay         time.Duration
		count         int
	}{
		{name: "error threshold", failure: "http_5xx", count: 3},
		{name: "request timeout", failure: "timeout", delay: 1200 * time.Millisecond, count: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				time.Sleep(tt.delay)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer srv.Close()
			client, endpoint, err := localClient(srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer client.CloseIdleConnections()
			o := options{seed: 9, batch: 1, rps: 4, concurrency: 1}
			budget := 64 << 10
			sensors := []sensor{{id: 1, token: "fixture-token"}}
			r, _ := o.load(t.Context(), client, endpoint, sensors, 3*time.Second, time.Now(), false, false, &budget)
			if r.StopReason == "" || r.Errors[tt.failure] != tt.count || r.Requests != tt.count || r.Skipped != r.Planned-tt.count {
				t.Fatalf("load did not stop as expected: %+v", r)
			}
		})
	}
}
