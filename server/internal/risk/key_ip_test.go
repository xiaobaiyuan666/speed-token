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

func TestKeyIPSpreadAndOptionalPause(t *testing.T) {
	k := settletest.New(t)
	s := New(k.S, nil)
	buyer, seller := k.User(0, "", true), k.User(0, "", true)
	key := testfx.APIKey(t, k.DB, buyer, "本地测试", 1, nil, nil)
	k.Exec(`UPDATE system_settings SET value='1' WHERE key='ip_count_max'`)
	now := k.Clk.Now()
	usage := func(ip string, ago time.Duration, amount int64) {
		k.Exec(`INSERT INTO usage_records(id,litellm_call_id,user_id,seller_id,model_code,usage_source,call_type,buyer_cost,paid_by_cash_refundable,
            billing_state,request_time,source,api_key_id,client_ip) VALUES($1,$2,$3,$4,'gpt-4o',1,1,$5,$5,1,$6,1,$7,$8)`,
			ids.New(), ids.NewRequestID(), buyer, seller, amount, now.Add(-ago), key, ip)
	}
	run := func(want int) {
		t.Helper()
		if n, err := s.KeySpike(k.Ctx); err != nil || n != want {
			t.Fatalf("event count %d want %d err %v", n, want, err)
		}
	}
	usage("192.0.2.2", 61*time.Minute, 3)
	usage("192.0.2.1", 4*time.Minute, 1)
	usage("192.0.2.1", 3*time.Minute, 1)
	run(0)
	usage("192.0.2.3", 2*time.Minute, 2)
	run(1)
	run(0)
	if k.Int64(`SELECT count(*) FROM messages WHERE user_id=$1 AND title='API Key 来源地址增多'`, buyer) != 1 {
		t.Fatal("应只通知持有人一次")
	}
	if k.Int64(`SELECT count(*) FROM risk_events WHERE rule_code='key_ip_spread' AND evidence::text LIKE '%192.0.2.%'`) != 0 {
		t.Fatal("不应复制具体地址")
	}
	usage("192.0.2.3", time.Minute, 30_000_000)
	run(1)
	if k.Int64(`SELECT status FROM api_keys WHERE id=$1`, key) != int64(enum.KeyEnabled) {
		t.Fatal("未开启开关不能自动停用")
	}
	k.Exec(`UPDATE system_settings SET value='true' WHERE key='key_ip_spike_pause'`)
	s.Settings = settings.New(k.DB)
	run(1)
	run(0)
	if k.Int64(`SELECT status FROM api_keys WHERE id=$1`, key) != int64(enum.KeyDisabled) || k.Int64(`SELECT count(*) FROM messages WHERE user_id=$1 AND title='API Key 已暂停'`, buyer) != 1 {
		t.Fatal("双条件应暂停并通知一次")
	}
	if k.Int64(`SELECT count(*) FROM audit_logs WHERE action='api_key.admin_disable' AND actor_type=$1`, enum.ActorSystem) != 1 {
		t.Fatal("缺少系统操作审计")
	}
}
