package retention

import (
	"testing"
	"time"
)

// 清理下限只能抬高，不能被调小的参数压低。
func TestFloors(t *testing.T) {
	now := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	if got := MetadataLogCutoff(now, 7); !got.Equal(now.AddDate(0, 0, -190)) {
		t.Fatalf("metadata floor %v", got)
	}
	if got := MetadataLogCutoff(now, 400); !got.Equal(now.AddDate(0, 0, -400)) {
		t.Fatalf("metadata longer %v", got)
	}
	if got := TradeRecordCutoff(now, 30); got.Before(now.AddDate(3, 0, 0)) {
		t.Fatalf("trade floor %v", got)
	}
}

// 命中正文满 6 个日历月清除；处置元数据默认 365 天，且不低于 190 天下限。
func TestContentHitRetention(t *testing.T) {
	at := time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)
	if got := ContentHitBodyPurgeAt(at); !got.Equal(time.Date(2027, 5, 21, 8, 0, 0, 0, time.UTC)) {
		t.Fatalf("purge at %v", got)
	}
	if ContentHitMetaDefaultDays < MetadataLogMinDays {
		t.Fatal("元数据默认留存不能低于下限")
	}
}
