package keyquota

import (
	"testing"
	"time"

	"speedtoken/server/internal/platform/clock"
)

// 周期按北京时间切分；起点含、终点不含。
func TestPeriodBounds(t *testing.T) {
	bj := func(s string) time.Time {
		v, err := time.ParseInLocation("2006-01-02 15:04", s, clock.Shanghai)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	// 2026-11-18 是周三；UTC 16:30 = 北京时间次日 00:30
	now := bj("2026-11-18 23:59")
	cases := []struct {
		p          int16
		start, end string
	}{
		{PeriodDay, "2026-11-18 00:00", "2026-11-19 00:00"},
		{PeriodWeek, "2026-11-16 00:00", "2026-11-23 00:00"},
		{PeriodMonth, "2026-11-01 00:00", "2026-12-01 00:00"},
	}
	for _, c := range cases {
		s, e := PeriodBounds(c.p, now)
		if !s.Equal(bj(c.start)) || !e.Equal(bj(c.end)) {
			t.Errorf("period %d: %v %v", c.p, s.In(clock.Shanghai), e.In(clock.Shanghai))
		}
	}
	// UTC 时间跨日：北京时间已是 19 日
	s, _ := PeriodBounds(PeriodDay, time.Date(2026, 11, 18, 16, 30, 0, 0, time.UTC))
	if !s.Equal(bj("2026-11-19 00:00")) {
		t.Fatalf("utc cross %v", s)
	}
	// 周日属于本周（周一起）
	s, _ = PeriodBounds(PeriodWeek, bj("2026-11-22 12:00"))
	if !s.Equal(bj("2026-11-16 00:00")) {
		t.Fatalf("sunday %v", s)
	}
	// 年末月
	s, e := PeriodBounds(PeriodMonth, bj("2026-12-31 10:00"))
	if !s.Equal(bj("2026-12-01 00:00")) || !e.Equal(bj("2027-01-01 00:00")) {
		t.Fatalf("december %v %v", s, e)
	}
	if s, e := PeriodBounds(PeriodNone, now); !s.IsZero() || !e.IsZero() {
		t.Fatal("none")
	}
	for _, code := range []string{"none", "day", "week", "month"} {
		p, ok := ParsePeriod(code)
		if !ok || PeriodCode(p) != code {
			t.Fatal(code)
		}
	}
	if _, ok := ParsePeriod("year"); ok {
		t.Fatal("year")
	}
}
