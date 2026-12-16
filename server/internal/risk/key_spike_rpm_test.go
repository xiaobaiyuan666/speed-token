package risk

import (
	"testing"
	"time"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/settlement/settletest"
)

func TestSpikeRPMLifecycle(t *testing.T) {
	k := settletest.New(t)
	s := New(k.S, nil)
	buyer, seller := k.User(0, "", true), k.User(0, "", true)
	key := testfx.APIKey(t, k.DB, buyer, "临时限速", 1, nil, nil)
	k.Exec(`UPDATE api_keys SET rpm_limit=9,tpm_limit=1000 WHERE id=$1`, key)
	usage := func() {
		k.Exec(`INSERT INTO usage_records (id,litellm_call_id,user_id,seller_id,model_code,usage_source,call_type,buyer_cost,paid_by_cash_refundable,
             billing_state,request_time,source,api_key_id) VALUES($1,$2,$3,$4,'gpt-4o',1,1,30000000,30000000,1,$5,1,$6)`,
			ids.New(), ids.NewRequestID(), buyer, seller, k.Clk.Now().Add(-time.Minute), key)
	}
	check := func(want int64, sql string, args ...any) {
		t.Helper()
		if got := k.Int64(sql, args...); got != want {
			t.Fatalf("%s got %d want %d", sql, got, want)
		}
	}
	run := func(want int) {
		t.Helper()
		if n, err := s.KeySpike(k.Ctx); err != nil || n != want {
			t.Fatalf("events %d want %d err %v", n, want, err)
		}
	}
	count := func(want int64) {
		t.Helper()
		check(want, `SELECT count(*) FROM api_key_spike_limits WHERE api_key_id=$1`, key)
	}
	usage()
	run(1)
	count(0)
	k.Exec(`UPDATE system_settings SET value='2' WHERE key='key_spike_rpm'`)
	k.Exec(`UPDATE system_settings SET value='1' WHERE key=$1`, automation.SettingRepeatMax)
	s.Settings.Invalidate()
	start := k.Clk.Now()
	run(0)
	k.Clk.Advance(5 * time.Minute)
	run(0)
	check(1, `SELECT count(*) FROM api_key_spike_limits WHERE api_key_id=$1 AND rpm=2 AND expires_at=$2`, key, start.Add(time.Hour))
	check(1, `SELECT count(*) FROM messages WHERE user_id=$1 AND title='API Key 消费突增，已临时限速'`, buyer)
	check(1, `SELECT count(*) FROM audit_logs WHERE action='api_key.spike_limit' AND actor_type=$1 AND auto_rule='risk.key_spike_limit' AND auto_rule_version=1`, enum.ActorSystem)
	check(1, `SELECT count(*) FROM risk_events WHERE evidence ? 'owner_notified_at' AND evidence->>'temporary_rpm'='2'`)
	k.Exec(`UPDATE api_keys SET rpm_limit=7,status=$2 WHERE id=$1`, key, enum.KeyDisabled)
	k.Clk.Advance(55 * time.Minute)
	run(0)
	run(0)
	count(0)
	check(1, `SELECT count(*) FROM messages WHERE user_id=$1 AND title='API Key 临时限速已结束'`, buyer)
	check(1, `SELECT count(*) FROM audit_logs WHERE action='api_key.spike_restore'`)
	check(1, `SELECT count(*) FROM api_keys WHERE id=$1 AND rpm_limit=7 AND tpm_limit=1000 AND status=$2`, key, enum.KeyDisabled)
	// 第二次命中超过本测试的重复阈值，维持提醒并进入人工复核。不重复升级。
	k.Exec(`UPDATE api_keys SET status=$2 WHERE id=$1`, key, enum.KeyEnabled)
	k.Exec(`UPDATE system_settings SET value='1' WHERE key='spike_ratio'`)
	s.Settings.Invalidate()
	usage()
	run(1)
	run(0)
	count(0)
	check(1, `SELECT count(*) FROM risk_events WHERE auto_repeat_at IS NOT NULL AND status=$1`, enum.RiskPending)
	check(1, `SELECT count(*) FROM auto_actions WHERE rule='risk.key_spike_limit' AND outcome=$1`, automation.OutcomeRepeat)
}

func TestSpikeRPMDisabledAndPausePriority(t *testing.T) {
	k := settletest.New(t)
	s := New(k.S, nil)
	buyer, seller := k.User(0, "", true), k.User(0, "", true)
	key := testfx.APIKey(t, k.DB, buyer, "临时限速", 1, nil, nil)
	k.Exec(`UPDATE system_settings SET value='1' WHERE key IN ('key_spike_rpm','ip_count_max')`)
	k.Exec(`UPDATE system_settings SET value='true' WHERE key='key_ip_spike_pause'`)
	for _, ip := range []string{"192.0.2.1", "192.0.2.2"} {
		k.Exec(`INSERT INTO usage_records (id,litellm_call_id,user_id,seller_id,model_code,usage_source,call_type,buyer_cost,paid_by_cash_refundable,
             billing_state,request_time,source,api_key_id,client_ip) VALUES($1,$2,$3,$4,'gpt-4o',1,1,30000000,30000000,1,$5,1,$6,$7)`,
			ids.New(), ids.NewRequestID(), buyer, seller, k.Clk.Now().Add(-time.Minute), key, ip)
	}
	if n, err := s.KeySpike(k.Ctx); err != nil || n != 2 {
		t.Fatalf("dual %d %v", n, err)
	}
	if k.Int64(`SELECT status FROM api_keys WHERE id=$1`, key) != int64(enum.KeyDisabled) || k.Int64(`SELECT count(*) FROM api_key_spike_limits`) != 0 {
		t.Fatal("已暂停时不应叠加临时限速")
	}
	// 关闭策略应移除尚未到期的窗口，不重新启用已暂停的 Key。
	k.Exec(`INSERT INTO api_key_spike_limits(api_key_id,event_id,rpm,expires_at) VALUES($1,$2,3,$3)`, key, ids.New(), k.Clk.Now().Add(time.Hour))
	k.Exec(`UPDATE system_settings SET value='0' WHERE key='key_spike_rpm'`)
	s.Settings.Invalidate()
	if _, err := s.KeySpike(k.Ctx); err != nil {
		t.Fatal(err)
	}
	if k.Int64(`SELECT count(*) FROM api_key_spike_limits`) != 0 || k.Int64(`SELECT status FROM api_keys WHERE id=$1`, key) != int64(enum.KeyDisabled) {
		t.Fatal("关闭策略不得改变 Key 状态")
	}
}
