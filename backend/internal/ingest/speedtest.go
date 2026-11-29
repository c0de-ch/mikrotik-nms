package ingest

import (
	"fmt"
	"time"

	"github.com/mikrotik-nms/backend/internal/database/queries"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
)

// SpeedSample is a speed test's run as speed_samples stores it and the API
// and browsers are given it; at is when the run ended (zero: the insert's
// time).
func SpeedSample(testID string, run edgeproto.SpeedTestRun, at time.Time) *queries.SpeedSample {
	s := &queries.SpeedSample{
		TestID: testID, DeviceID: run.DeviceID,
		Mbps: run.Mbps, Bytes: run.Bytes, DurationMs: run.DurationMs, Error: run.Error,
	}
	if !at.IsZero() {
		s.RecordedAt = at.UTC()
	}
	return s
}

// ApplySpeedTestRun stores a speed test's run as a sample
// (edgeproto.KindSpeedTestRun; queries.InsertSpeedSample), recorded_at the
// observation's time. Its notice gives the browsers the stored sample, id
// included, on connectivity.speed. A test that is gone cannot be stored
// against (its samples reference it), which fails the apply.
func ApplySpeedTestRun(tx queries.DBTX, o edgeproto.Observation) ([]Notice, error) {
	run, ok := o.Body.(edgeproto.SpeedTestRun)
	if !ok {
		return nil, fmt.Errorf("ingest: %s %q: body is %T, want edgeproto.SpeedTestRun", o.Kind, o.Subject, o.Body)
	}
	if o.Subject == "" {
		return nil, fmt.Errorf("ingest: %s without a test", o.Kind)
	}
	sample := SpeedSample(o.Subject, run, o.ObservedAt)
	if err := queries.InsertSpeedSample(tx, sample); err != nil {
		return nil, fmt.Errorf("ingest: speed sample of test %s: %w", o.Subject, err)
	}
	return []Notice{{Topic: "connectivity.speed", Data: sample}}, nil
}
