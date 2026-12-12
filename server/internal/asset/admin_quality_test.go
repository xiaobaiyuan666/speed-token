package asset_test

import (
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 管理端挂牌列表带 metrics_7d 与 last_sample（最近一次已出结论的抽检，含计量偏差）。
func TestAdminListingQuality7dAndLastSample(t *testing.T) {
	k := newKit(t)
	s := k.Seller(enum.KYCEnterprise)
	f := k.Listing(s.ID, "q7.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, k.Clock.Now().Add(-time.Hour))
	ops := k.Staff(enum.RoleOperator)

	// 还没有 7 天指标与抽检：成功率为 null，last_sample 为 null
	r := ops.Do("GET", "/api/admin/listings?status=listed", nil)
	if r.Status != 200 || !strings.Contains(string(r.Body), `"metrics_7d":{"success_rate_ppm":null`) || !strings.Contains(string(r.Body), `"last_sample":null`) {
		t.Fatalf("empty %s", r.Body)
	}

	k.Exec(`INSERT INTO listing_metrics (listing_id, time_window, success_rate_ppm, ttft_p50_ms, rate_429_ppm, sample_n) VALUES ($1, $2, 987000, 420, 1000, 500)`,
		f.ListingID, enum.Window7d)
	now := k.Clock.Now()
	older, latest, running := ids.New(), ids.New(), ids.New()
	// 较早一次抽检失败；最近一次抽检通过、计量偏差 in 1.2% out -0.5%；更晚的抽检还在进行中（不算结论）；人工验真不算抽检
	k.Exec(`INSERT INTO verification_reports (id, listing_id, trigger, verdict, items, started_at, finished_at) VALUES
		($1, $4, 2, 2, '{}', $5::timestamptz - interval '2 days', $5::timestamptz - interval '2 days'),
		($2, $4, 2, 1, '{"groups":{"metering":{"status":"pass","checks":[{"code":"V3","status":"pass"},{"code":"V4","status":"pass","metrics":{"in_deviation_ppm":12000,"out_deviation_ppm":-5000}}]}}}',
		 $5::timestamptz - interval '3 hours', $5::timestamptz - interval '2 hours'),
		($3, $4, 2, NULL, '{}', $5::timestamptz - interval '1 minute', NULL),
		($6, $4, 3, 2, '{}', $5::timestamptz - interval '30 minutes', $5::timestamptz - interval '20 minutes')`,
		older, latest, running, f.ListingID, now, ids.New())

	r = ops.Do("GET", "/api/admin/listings?status=listed", nil)
	items := r.M(t)["items"].([]any)
	if r.Status != 200 || len(items) != 1 {
		t.Fatalf("list %s", r.Body)
	}
	it := items[0].(map[string]any)
	m7 := it["metrics_7d"].(map[string]any)
	if m7["success_rate_ppm"].(float64) != 987000 || m7["ttft_p50_ms"].(float64) != 420 || m7["sample_n"].(float64) != 500 {
		t.Fatalf("metrics_7d %v", m7)
	}
	ls, _ := it["last_sample"].(map[string]any)
	if ls == nil || ls["report_id"] != ids.Format(ids.VerifyReport, latest) || ls["verdict"] != "pass" ||
		ls["in_deviation_ppm"].(float64) != 12000 || ls["out_deviation_ppm"].(float64) != -5000 {
		t.Fatalf("last_sample %v", ls)
	}
	// 单条接口同结构
	one := ops.Do("GET", "/api/admin/listings/"+ids.Format(ids.Listing, f.ListingID), nil).M(t)
	if one["last_sample"].(map[string]any)["report_id"] != ids.Format(ids.VerifyReport, latest) || one["metrics_7d"].(map[string]any)["sample_n"].(float64) != 500 {
		t.Fatalf("single %v", one)
	}
}
