package clock

import (
	"testing"
	"time"
)

func TestFake(t *testing.T) {
	start := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)
	f := NewFake(start)
	f.Advance(time.Hour)
	if !f.Now().Equal(start.Add(time.Hour)) {
		t.Fatal("advance")
	}
	var _ Clock = Real{}
	if Shanghai.String() == "" {
		t.Fatal("tz")
	}
	if got := start.In(Shanghai).Hour(); got != 8 {
		t.Fatalf("shanghai offset %d", got)
	}
}
