package risk

import (
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/settlement/settletest"
)

func TestKeyClientErrorsAlertOnly(t *testing.T) {
	k := settletest.New(t)
	s := New(k.S, nil)
	user := k.User(0, "", true)
	key := testfx.APIKey(t, k.DB, user, "测试", 1, nil, nil)
	other := testfx.APIKey(t, k.DB, user, "其他", 1, nil, nil)
	// 计量按天分区。固定在已建分区的当日正午，避免时间窗口横跨日期。
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)
	k.Clk.Set(now)
	meter := func(key int64, base string, attempt int, status int, at time.Time) {
		k.Exec(`INSERT INTO request_meters(request_id,base_request_id,attempt,api_key_id,user_id,model_code,status_code,created_at)
			VALUES($1,$2,$3,$4,$5,'m',$6,$7)`, ids.NewRequestID(), base, attempt, key, user, status, at)
	}
	run := func(want int) {
		t.Helper()
		if n, err := s.KeyClientErrors(k.Ctx); err != nil || n != want {
			t.Fatalf("events %d want %d: %v", n, want, err)
		}
	}
	// 90 次拒绝，同一买家的另一个 Key、窗口之外的请求、断连和重试前的响应均不混入。
	k.Exec(`INSERT INTO gateway_rejections(id,request_id,user_id,api_key_id,call_type,status_code,error_code,message,repeat_count,created_at)
		VALUES ($1,$2,$3,$4,1,403,'rejected','test',89,$5)`, ids.New(), ids.NewRequestID(), user, key, now.Add(-time.Minute))
	meter(other, "other", 0, 400, now.Add(-time.Minute))
	meter(key, "old", 0, 400, now.Add(-11*time.Minute))
	meter(key, "later", 0, 400, now)
	meter(key, "closed", 0, 499, now.Add(-time.Minute))
	for i := 0; i < 9; i++ {
		meter(key, ids.NewRequestID(), 0, 200, now.Add(-time.Minute))
	}
	run(0) // 90 / 99，未达到默认最低样本数
	meter(key, "retry", 0, 429, now.Add(-time.Minute))
	meter(key, "retry", 1, 200, now.Add(-time.Minute))
	run(0) // 90 / 100，恰好 90% 不告警
	meter(key, "new", 0, 400, now.Add(-time.Minute))
	run(1)
	run(0)
	if k.Int64(`SELECT count(*) FROM risk_events WHERE rule_code='key_4xx_ratio' AND subject_id=$1 AND action=$2
		AND evidence->>'requests'='101' AND evidence->>'responses_4xx'='91'`, key, enum.RiskAlert) != 1 {
		t.Fatal("应记录同一 Key 的请求量和 4xx 次数")
	}
	if k.Int64(`SELECT status FROM api_keys WHERE id=$1`, key) != int64(enum.KeyEnabled) ||
		k.Int64(`SELECT count(*) FROM messages WHERE user_id=$1`, user) != 0 {
		t.Fatal("仅向运营告警，不应停用或通知客户")
	}
	k.Exec(`UPDATE system_settings SET value='0' WHERE key='key_4xx_min_requests'`)
	s.Settings = settings.New(k.DB)
	run(0)
	k.Exec(`UPDATE system_settings SET value='1' WHERE key='key_4xx_min_requests'`)
	s.Settings = settings.New(k.DB)
	run(1) // 调低后另一个 Key 才命中。
	k.Clk.Advance(time.Hour)
	run(0)
}
