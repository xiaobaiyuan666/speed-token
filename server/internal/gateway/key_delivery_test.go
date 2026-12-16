package gateway

import (
	"encoding/json"
	"speedtoken/server/internal/platform/enum"
	"testing"
	"time"
)

func TestKeyDelivery(t *testing.T) {
	w := newWorld(t)
	now := w.fixNow()
	uid, key, kid := w.buyerKey(rich, keySpec{})
	pid := w.newProject(uid, kid, "交付核对")
	_, k2 := w.key(uid, keySpec{})
	other := w.user()
	at := now.Add(-time.Hour)
	const charged, failed = enum.BillingCharged, enum.BillingFailed
	// 一个跨模型重试单和一笔 200 后断流。买家自定义追踪号可能与平台请求号重名。
	w.usage(usageRow{Call: "start", Base: "start", User: uid, Key: kid, Model: "m-first", State: failed, At: at})
	w.usage(usageRow{Call: "start.1", Base: "start", User: uid, Key: kid, Model: "m-alt", State: charged, In: 100, Out: 10, Cost: 200, At: at.Add(time.Second)})
	w.exec(`UPDATE usage_records SET attempts='[{"status_code":503},{"status_code":429},{"status_code":200}]' WHERE litellm_call_id='start.1'`)
	w.usage(usageRow{Call: "stream", Base: "stream", ClientReq: "start", User: uid, Key: kid, Model: "m-alt", State: charged, In: 10, Out: 2, Cost: 20, At: at.Add(time.Minute)})
	w.exec(`UPDATE usage_records SET error_code='upstream_error',is_stream=true WHERE litellm_call_id='stream'`)
	w.usage(usageRow{Call: "same-project", User: uid, Key: k2, Model: "m-alt", State: charged, Cost: 5, At: at})
	w.usage(usageRow{Call: "wrong-user", Base: "start", User: other, Key: kid, Model: "private", State: charged, Cost: 999, At: at.Add(time.Minute)})
	w.exec(`UPDATE usage_records SET project_id=$1`, pid)
	for _, tc := range []struct {
		suffix string
		extra  int64
	}{{"", 0}, {"?scope=project", 1}} {
		r := w.do("GET", "/v1/usage"+tc.suffix, nil, bearer(key))
		var v struct {
			Totals UsageLine
			Models []UsageLine
		}
		if r.Status != 200 || json.Unmarshal([]byte(r.Body), &v) != nil || len(v.Models) != 1 || v.Models[0].Model != "m-alt" {
			t.Fatal(r.Body)
		}
		v.Models[0].Model = ""
		if v.Totals != v.Models[0] || v.Totals.Requests != 2+tc.extra || v.Totals.Succeeded != 2+tc.extra || v.Totals.Delivered != 1+tc.extra || v.Totals.Retried != 1 || v.Totals.Recovered != 1 || v.Totals.ChargedIncomplete != 1 || v.Totals.InTokens != 110 || v.Totals.CostMicros != 220+tc.extra*5 {
			t.Fatal(r.Body)
		}
	}
	check := func(id, base, outcome string, cost int64, n int) {
		t.Helper()
		r := w.do("GET", "/v1/generation?id="+id, nil, bearer(key))
		var g Generation
		if r.Status != 200 || json.Unmarshal([]byte(r.Body), &g) != nil || g.ID != base || g.Model != "m-alt" || g.DeliveryOutcome == nil || *g.DeliveryOutcome != outcome || g.CostMicros == nil || *g.CostMicros != cost || g.Attempts != n {
			t.Fatal(r.Body)
		}
	}
	check("start", "start", "delivered", 200, 3)
	check("start.1", "start", "delivered", 200, 3)
	check("stream", "stream", "stream_errors", 20, 1)
	for _, id := range []string{"same-project", "wrong-user"} {
		if r := w.do("GET", "/v1/generation?id="+id, nil, bearer(key)); r.Status != 404 {
			t.Fatal(r.Body)
		}
	}
	// 两条失败以结束时间判定末次，不以写入次序或买家追踪号判定。
	w.usage(usageRow{Call: "last.1", Base: "last", User: uid, Key: kid, Model: "m-alt", State: failed, At: at})
	w.usage(usageRow{Call: "last", Base: "last", User: uid, Key: kid, Model: "m-first", State: failed, At: at.Add(time.Second)})
	w.exec(`UPDATE usage_records SET status_code=429,ended_at=request_time+interval '3s' WHERE litellm_call_id='last.1'`)
	check("last", "last", "limited", 0, 2)
	w.usage(usageRow{Call: "legacy", User: uid, Key: kid, Model: "m-alt", State: charged, Cost: 5, At: at})
	w.exec(`UPDATE usage_records SET base_request_id='',client_disconnected=true WHERE litellm_call_id='legacy'`)
	check("legacy", "legacy", "disconnected", 5, 1)
}
