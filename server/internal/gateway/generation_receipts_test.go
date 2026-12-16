package gateway

import (
	"encoding/json"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
)

func TestGenerationReceipts(t *testing.T) {
	w := newWorld(t)
	at := w.fixNow().Add(-time.Minute)
	uid, key, kid := w.buyerKey(rich, keySpec{})
	otherKey, otherID := w.key(uid, keySpec{})
	otherUser := w.user()
	listing := w.simpleModel("m-receipt", "ok")
	get := func(key, id string, status int) Generation {
		t.Helper()
		r := w.do("GET", "/v1/generation?id="+id, nil, bearer(key))
		var result Generation
		if r.Status != status || status == 200 && json.Unmarshal([]byte(r.Body), &result) != nil {
			t.Fatalf("%s: %d %s", id, r.Status, r.Body)
		}
		return result
	}
	// 输出中断和输出审核拦截都可能产生扣费，计量有错误码也必须等入账。
	w.exec(`INSERT INTO request_meters(request_id,base_request_id,model_code,listing_id,user_id,api_key_id,created_at,
        status_code,error_code,is_stream,content_forwarded,usage_seen,safety_blocked)
        VALUES ('broken','broken','m-receipt',$1,$2,$3,$4,200,'upstream_error',true,true,false,0),
               ('guard','guard','m-receipt',$1,$2,$3,$4,400,'content_blocked',false,false,true,2)`, listing.ID, uid, kid, at)
	for _, id := range []string{"broken", "guard"} {
		gen := get(key, id, 200)
		if gen.ID != id || gen.Status != "pending" || gen.DeliveryOutcome != nil || gen.CostMicros != nil || gen.ErrorCode == nil {
			t.Fatalf("pending output: %+v", gen)
		}
	}
	// 第一轮已记失败，下一次重试已经返回成功但未入账。其他 Key、账号的计量必须隔离。
	w.usage(usageRow{Call: "retry", Base: "retry", ClientReq: "trace", User: uid, Key: kid, Model: "m-first", State: enum.BillingFailed, At: at})
	w.usage(usageRow{Call: "unrelated", ClientReq: "retry.1", User: uid, Key: kid, Model: "m-other", State: enum.BillingCharged, Cost: 999, At: at.Add(time.Second)})
	w.exec(`INSERT INTO request_meters(request_id,base_request_id,attempt,model_code,user_id,api_key_id,created_at,status_code,billed_at)
        VALUES ('retry','retry',0,'m-first',$1,$2,$3,502,$3),
               ('retry.1','retry',1,'m-mid',$1,$2,$3,429,$3),
               ('retry.2','retry',2,'m-final',$1,$2,$3,200,NULL),
               ('retry.3','retry',3,'wrong-key',$1,$4,$3,502,NULL),
               ('retry.4','retry',4,'wrong-user',$5,$2,$3,502,NULL)`, uid, kid, at, otherID, otherUser)
	for _, id := range []string{"retry", "retry.1", "retry.2", "trace"} {
		gen := get(key, id, 200)
		if gen.ID != "retry" || gen.Status != "pending" || gen.Model != "m-final" || gen.CostMicros != nil || gen.DeliveryOutcome != nil || gen.Attempts != 3 {
			t.Fatalf("intermediate %s: %+v", id, gen)
		}
	}
	// 只有末次和最早的失败有用量行。按中间尝试号也必须查到整条链的最终账单。
	w.usage(usageRow{Call: "retry.2", Base: "retry", User: uid, Key: kid, Model: "m-final", State: enum.BillingCharged, Cost: 72000, At: at})
	billed := func() {
		t.Helper()
		gen := get(key, "retry.1", 200)
		if gen.ID != "retry" || gen.Status != "success" || gen.Model != "m-final" || gen.CostMicros == nil || *gen.CostMicros != 72000 ||
			gen.DeliveryOutcome == nil || *gen.DeliveryOutcome != "delivered" || gen.Attempts != 3 {
			t.Fatalf("billed: %+v", gen)
		}
	}
	billed()
	get(otherKey, "retry.1", 404)
	w.exec(`UPDATE usage_records SET attempts='[{"attempt":0,"status_code":502},{"attempt":1,"status_code":429},{"attempt":2,"status_code":200}]'
        WHERE litellm_call_id='retry.2'`)
	w.exec(`DELETE FROM request_meters WHERE user_id=$1 AND api_key_id=$2 AND base_request_id='retry'`, uid, kid)
	billed()
	get(otherKey, "retry.1", 404)
	for _, id := range []string{"retry.0", "retry.01", "retry.3", "retry.4", "retry.6"} {
		get(key, id, 404)
	}
}
