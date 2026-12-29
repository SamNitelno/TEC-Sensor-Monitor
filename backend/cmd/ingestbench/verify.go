package main

import (
	"context"
	"time"
)

type readingKey struct {
	sensorID int64
	timeUS   int64
}

func addReadings(expected map[readingKey]reading, j job) {
	for _, r := range j.readings {
		expected[readingKey{j.sensor.id, r.Time.UnixMicro()}] = r
	}
}

type dbCheck struct {
	Expected    int     `json:"expected_unique_keys"`
	Stored      int     `json:"stored_unique_keys"`
	Matched     int     `json:"matched_values"`
	Missing     int     `json:"missing_keys"`
	Unexpected  int     `json:"unexpected_keys"`
	Mismatched  int     `json:"mismatched_values"`
	NewUnique   int     `json:"new_unique_keys"`
	NewUniquePS float64 `json:"new_unique_keys_per_second"`
}

func (s *stand) verify(ctx context.Context, sensors []sensor, expected map[readingKey]reading,
	elapsed float64, replay bool,
) (dbCheck, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	ids := make([]int64, len(sensors))
	for i, sensor := range sensors {
		ids[i] = sensor.id
	}
	rows, err := s.pool.Query(ctx, `SELECT sensor_id, time, current_a, power_w FROM readings WHERE sensor_id = ANY($1)`, ids)
	if err != nil {
		return dbCheck{}, err
	}
	defer rows.Close()
	check := dbCheck{Expected: len(expected)}
	for rows.Next() {
		var id int64
		var stamp time.Time
		var current float64
		var power *float64
		if err := rows.Scan(&id, &stamp, &current, &power); err != nil {
			return dbCheck{}, err
		}
		check.Stored++
		want, ok := expected[readingKey{id, stamp.UnixMicro()}]
		switch {
		case !ok:
			check.Unexpected++
		case current != want.Current || power == nil || *power != want.Power:
			check.Mismatched++
		default:
			check.Matched++
		}
	}
	if err := rows.Err(); err != nil {
		return dbCheck{}, err
	}
	check.Missing = check.Expected - check.Matched - check.Mismatched
	if replay {
		// The prime verified every expected key before the replay started.
		check.NewUnique = check.Unexpected
	} else {
		check.NewUnique = check.Stored
	}
	check.NewUniquePS = float64(check.NewUnique) / elapsed
	return check, nil
}
