package catalog

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
)

// 写法不同但去掉差异后唯一对上目录模型的名字：检测里不记缺口；已记的缺口在关闭时标「已加入目录」并记统一模型名。
func TestGapsClosedByNameKey(t *testing.T) {
	d, _, _ := setup(t)
	bg := context.Background()
	now := time.Now().UTC()
	testfx.Model(t, d.DB, "claude-test-4-8", "Anthropic", enum.OriginOverseas, 1, 1)
	s := testfx.Seller(t, d.DB, enum.KYCEnterprise, false)
	if err := RecordGaps(bg, d.DB, s, []string{"claude-test-4.8", "anthropic/claude-test-4-8", "claude-unknown-9"}, now); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = d.DB.QueryRow(bg, `SELECT count(*) FROM catalog_gaps WHERE status = $1`, GapOpen).Scan(&n)
	if n != 1 {
		t.Fatalf("only the unknown name should be a gap, got %d", n)
	}
	// 早先记下的（匹配规则上线前）
	if _, err := d.DB.Exec(bg, `INSERT INTO catalog_gaps (name, status, occurrences, requested, first_seen_at, last_seen_at) VALUES ('claude-test-4.8', $1, 1, false, $2, $2)`, GapOpen, now); err != nil {
		t.Fatal(err)
	}
	if err := CloseAddedGaps(bg, d.DB, now); err != nil {
		t.Fatal(err)
	}
	var st int16
	var code *string
	if err := d.DB.QueryRow(bg, `SELECT status, model_code FROM catalog_gaps WHERE name = 'claude-test-4.8'`).Scan(&st, &code); err != nil {
		t.Fatal(err)
	}
	if st != GapAdded || code == nil || *code != "claude-test-4-8" {
		t.Fatalf("gap %d %v", st, code)
	}
	if err := d.DB.QueryRow(bg, `SELECT status FROM catalog_gaps WHERE name = 'claude-unknown-9'`).Scan(&st); err != nil || st != GapOpen {
		t.Fatalf("unknown gap %d %v", st, err)
	}
}
