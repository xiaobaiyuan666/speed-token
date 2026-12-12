package gateway

import (
	"testing"
	"time"
)

// Meter.SafetyBlocked 经 Redis 流落到 request_meters.safety_blocked（只是标记，不带正文）。
func TestMeterSafetyBlockedPersisted(t *testing.T) {
	w := newWorld(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	w.g.meters.Publish(w.ctx, &Meter{RequestID: "req_cs_in", ModelCode: "x", StartedAt: now, EndedAt: now, StatusCode: 400,
		ErrorCode: "content_blocked", SafetyBlocked: SafetyInput})
	w.g.meters.Publish(w.ctx, &Meter{RequestID: "req_cs_none", ModelCode: "x", StartedAt: now, EndedAt: now, StatusCode: 200})
	if _, err := FlushMeters(w.ctx, w.pool, w.rdb, "t"); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]int16{"req_cs_in": SafetyInput, "req_cs_none": SafetyNone} {
		var got int16
		if err := w.pool.QueryRow(w.ctx, `SELECT safety_blocked FROM request_meters WHERE request_id = $1`, id).Scan(&got); err != nil || got != want {
			t.Fatalf("%s safety_blocked %d %v", id, got, err)
		}
	}
}
