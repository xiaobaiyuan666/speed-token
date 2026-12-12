package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/keyquota"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/redisx"
)

// Key 周期额度、自定义 RPM / TPM、Key 查询接口（/v1/credits、/v1/usage、/v1/generation）。

// ---- 纯函数 ----

func TestA392PeriodQuotaErrText(t *testing.T) {
	reset := time.Date(2026, 11, 23, 0, 0, 0, 0, clock.Shanghai)
	e := periodQuotaErr(keyquota.PeriodWeek, reset.UTC())
	if e.Status != 403 || e.Code != errQuota.Code {
		t.Fatalf("code: %d %s", e.Status, e.Code)
	}
	if !strings.Contains(e.Message, "本周") || !strings.Contains(e.Message, "2026-11-23 00:00") {
		t.Fatalf("message: %s", e.Message)
	}
	for p, want := range map[int16]string{keyquota.PeriodDay: "今日", keyquota.PeriodMonth: "本月"} {
		if !strings.Contains(periodQuotaErr(p, reset).Message, want) {
			t.Fatalf("period %d label", p)
		}
	}
}

func TestA392KeyRPMTakesStricter(t *testing.T) {
	g := &Gateway{}
	small, big := int32(5), int32(100_000)
	if l, e := g.keyRPM(context.Background(), &caller{}); l != defaultKeyRPM || e != errRateKey {
		t.Fatalf("default: %d", l)
	}
	if l, e := g.keyRPM(context.Background(), &caller{RPMLimit: &small}); l != 5 || e != errRateKeyCustom {
		t.Fatalf("custom: %d", l)
	}
	if l, e := g.keyRPM(context.Background(), &caller{RPMLimit: &big}); l != defaultKeyRPM || e != errRateKey {
		t.Fatalf("custom above platform default must not raise it: %d", l)
	}
}

func TestA392UsageRange(t *testing.T) {
	now := time.Date(2026, 11, 18, 1, 0, 0, 0, clock.Shanghai) // 北京时间 18 日凌晨（UTC 还是 17 日）
	q := func(kv ...string) url.Values {
		v := url.Values{}
		for i := 0; i+1 < len(kv); i += 2 {
			v.Set(kv[i], kv[i+1])
		}
		return v
	}
	from, to, sd, ed, e := usageRange(q(), now)
	if e != nil || sd != "2026-11-12" || ed != "2026-11-18" {
		t.Fatalf("default: %v %s %s", e, sd, ed)
	}
	if !from.Equal(time.Date(2026, 11, 12, 0, 0, 0, 0, clock.Shanghai)) || !to.Equal(time.Date(2026, 11, 19, 0, 0, 0, 0, clock.Shanghai)) {
		t.Fatalf("bounds: %s %s", from, to)
	}
	if _, _, _, _, e := usageRange(q("start", "2026-10-01", "end", "2026-10-31"), now); e != nil {
		t.Fatalf("31 days ok: %v", e)
	}
	for _, bad := range []url.Values{q("start", "2026-10-01", "end", "2026-11-01"), q("start", "2026-11-10", "end", "2026-11-01"),
		q("start", "2026/11/01"), q("end", "x")} {
		if _, _, _, _, e := usageRange(bad, now); e == nil || e.Status != 400 {
			t.Fatalf("%v should be rejected", bad)
		}
	}
}

// ---- 数据库 ----

// fixNow 固定网关时钟（分钟限速槽位不跨分钟）。
func (w *world) fixNow() time.Time {
	now := time.Now()
	w.g.setNow(func() time.Time { return now })
	return now
}

type usageRow struct {
	Call, Base, ClientReq, Tag string
	User, Key, Listing         int64
	Model                      string
	State                      int16
	Cost, In, Out              int64
	At                         time.Time
}

func (w *world) usage(r usageRow) {
	w.t.Helper()
	nz := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	var lst any
	if r.Listing != 0 {
		lst = r.Listing
	}
	w.exec(`INSERT INTO usage_records (id, litellm_call_id, base_request_id, user_id, api_key_id, listing_id, model_code, usage_source, call_type,
			billing_state, request_time, ended_at, source, buyer_cost, paid_by_cash_refundable, in_tokens, out_tokens, status_code, duration_ms, ttft_ms,
			client_request_id, usage_tag, is_stream)
		VALUES ($1,$2,$3,$4,$5,$6,$7,1,1,$8,$9,$9,1,$10::bigint,$10::bigint,$11,$12,200,1234,321,$13,$14,false)`,
		ids.New(), r.Call, nz(r.Base), r.User, r.Key, lst, r.Model, r.State, r.At, r.Cost, r.In, r.Out, nz(r.ClientReq), nz(r.Tag))
}

func (w *world) clearPeriodCache(kid int64) {
	InvalidatePeriodUsed(w.ctx, w.g, kid)
}

func TestA392PeriodQuota(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-pq", "ok")
	now := w.fixNow()
	uid, secret, kid := w.buyerKey(rich, keySpec{})
	w.exec(`UPDATE api_keys SET quota_period = $2, period_limit_micros = 10000 WHERE id = $1`, kid, keyquota.PeriodDay)
	t.Cleanup(func() { w.clearPeriodCache(kid) })
	call := func() resp { return w.do("POST", "/v1/chat/completions", chatBody("m-pq", nil), bearer(secret)) }

	// 昨天（北京时间）花的不算今天
	dayStart, dayEnd := keyquota.PeriodBounds(keyquota.PeriodDay, now)
	w.usage(usageRow{Call: "req_y", User: uid, Key: kid, Model: "m-pq", State: enum.BillingCharged, Cost: 50000, At: dayStart.Add(-time.Minute)})
	if r := call(); r.Status != 200 {
		t.Fatalf("yesterday spend must not count: %d %s", r.Status, r.Body)
	}
	// 今天已入账 6000 + 未计费的失败请求（不算）：没到 10000 放行
	w.usage(usageRow{Call: "req_t1", User: uid, Key: kid, Model: "m-pq", State: enum.BillingCharged, Cost: 6000, At: dayStart.Add(time.Minute)})
	w.usage(usageRow{Call: "req_t2", User: uid, Key: kid, Model: "m-pq", State: enum.BillingFailed, Cost: 0, At: dayStart.Add(time.Minute)})
	w.clearPeriodCache(kid)
	if r := call(); r.Status != 200 {
		t.Fatalf("under period limit: %d %s", r.Status, r.Body)
	}
	// 在途预留计入：6000 + 在途 4000 ≥ 10000 → 403
	rk := redisx.Key("gw", "keyres:"+ids.Encode(kid))
	w.rdb.Set(w.ctx, rk, 4000, time.Minute)
	r := call()
	w.rdb.Del(w.ctx, rk)
	if r.Status != 403 || r.code() != "key_quota_exceeded" {
		t.Fatalf("inflight counted: %d %s", r.Status, r.Body)
	}
	reset := dayEnd.In(clock.Shanghai).Format("2006-01-02 15:04")
	if !strings.Contains(r.Body, "今日") || !strings.Contains(r.Body, reset) {
		t.Fatalf("message must name period and reset time %s: %s", reset, r.Body)
	}
	// 已入账达到上限 → 403（缓存命中期内仍按缓存值；清缓存后按最新入账）
	w.usage(usageRow{Call: "req_t3", User: uid, Key: kid, Model: "m-pq", State: enum.BillingCharged, Cost: 4000, At: dayStart.Add(2 * time.Minute)})
	w.clearPeriodCache(kid)
	if r := call(); r.Status != 403 || r.code() != "key_quota_exceeded" {
		t.Fatalf("period exhausted: %d %s", r.Status, r.Body)
	}
	// 缓存里是 keyquota 同口径的数
	used, _ := w.rdb.Get(w.ctx, periodUsedKey(kid, keyquota.PeriodDay, dayStart)).Int64()
	u, err := keyquota.PeriodUsage(w.ctx, w.pool, kid, now)
	if err != nil || used != 10000 || u.UsedMicros != used {
		t.Fatalf("cache %d vs keyquota %d (%v)", used, u.UsedMicros, err)
	}
	// 改成按月、上限放宽：放行（与总额度互不影响）
	w.exec(`UPDATE api_keys SET quota_period = $2, period_limit_micros = 100000 WHERE id = $1`, kid, keyquota.PeriodMonth)
	if r := call(); r.Status != 200 {
		t.Fatalf("monthly wider limit: %d %s", r.Status, r.Body)
	}
	// 周期 = 不设：上限被忽略
	w.exec(`UPDATE api_keys SET quota_period = 0, period_limit_micros = 1 WHERE id = $1`, kid)
	if r := call(); r.Status != 200 {
		t.Fatalf("period none ignores limit: %d %s", r.Status, r.Body)
	}
	// 设了周期额度（没设总额度）的 Key 也做在途预留：请求结束后释放干净
	w.exec(`UPDATE api_keys SET quota_period = $2, period_limit_micros = 100000000 WHERE id = $1`, kid, keyquota.PeriodWeek)
	if r := call(); r.Status != 200 {
		t.Fatalf("weekly: %d %s", r.Status, r.Body)
	}
	if v := w.g.peek(w.ctx, "keyres:"+ids.Encode(kid)); v != 0 {
		t.Fatalf("reservation must be released: %d", v)
	}
}

func TestA392CustomRPM(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-rpm", "ok")
	now := w.fixNow()
	_, secret, kid := w.buyerKey(rich, keySpec{})
	w.exec(`UPDATE api_keys SET rpm_limit = 3 WHERE id = $1`, kid)
	k := redisx.Key("gw", "rpm", "key:"+ids.Encode(kid), fmt.Sprint(now.Unix()/60))
	t.Cleanup(func() { w.rdb.Del(context.Background(), k) })
	w.rdb.Set(w.ctx, k, 2, time.Minute)
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-rpm", nil), bearer(secret)); r.Status != 200 {
		t.Fatalf("3rd request within rpm 3: %d %s", r.Status, r.Body)
	}
	r := w.do("POST", "/v1/chat/completions", chatBody("m-rpm", nil), bearer(secret))
	if r.Status != 429 || r.code() != "rate_limit_exceeded" || !strings.Contains(r.Body, "RPM") {
		t.Fatalf("over custom rpm: %d %s", r.Status, r.Body)
	}
	want := fmt.Sprint(60 - now.Unix()%60)
	if r.Header.Get("Retry-After") != want {
		t.Fatalf("Retry-After %q want %q", r.Header.Get("Retry-After"), want)
	}
}

func TestA392CustomTPM(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-tpm", "ok")
	now := w.fixNow()
	_, secret, kid := w.buyerKey(rich, keySpec{})
	k := redisx.Key("gw", tpmKey(kid, fmt.Sprint(now.Unix()/60)))
	t.Cleanup(func() { w.rdb.Del(context.Background(), k) })

	// 单次输入就超过 TPM：拒绝
	w.exec(`UPDATE api_keys SET tpm_limit = 3 WHERE id = $1`, kid)
	r := w.do("POST", "/v1/chat/completions", chatBody("m-tpm", nil), bearer(secret))
	if r.Status != 429 || !strings.Contains(r.Body, "TPM") || r.Header.Get("Retry-After") == "" {
		t.Fatalf("input over tpm: %d %s", r.Status, r.Body)
	}
	if v := w.g.peek(w.ctx, tpmKey(kid, fmt.Sprint(now.Unix()/60))); v != 0 {
		t.Fatalf("rejected request must not be counted: %d", v)
	}
	// 宽松上限：放行，输入 + 输出计入本分钟
	w.exec(`UPDATE api_keys SET tpm_limit = 100000 WHERE id = $1`, kid)
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-tpm", nil), bearer(secret)); r.Status != 200 {
		t.Fatalf("under tpm: %d %s", r.Status, r.Body)
	}
	got := w.g.peek(w.ctx, tpmKey(kid, fmt.Sprint(now.Unix()/60)))
	if got <= 0 {
		t.Fatalf("tokens not counted: %d", got)
	}
	// 通过 TPM 准入、但转发前被拒（该模型没有在售挂牌）的请求，退回已计入的输入 token
	w.model(modelSpec{Code: "m-tpm-none", MaxOutput: 4096})
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-tpm-none", nil), bearer(secret)); r.Status == 200 {
		t.Fatalf("no listing must be rejected: %d %s", r.Status, r.Body)
	}
	if v := w.g.peek(w.ctx, tpmKey(kid, fmt.Sprint(now.Unix()/60))); v != got {
		t.Fatalf("pre-dispatch reject must release tpm: %d want %d", v, got)
	}
	// 本分钟已用满：拒绝
	w.rdb.Set(w.ctx, k, 100000, time.Minute)
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-tpm", nil), bearer(secret)); r.Status != 429 {
		t.Fatalf("minute full: %d %s", r.Status, r.Body)
	}
}

func TestA392Credits(t *testing.T) {
	w := newWorld(t)
	now := w.fixNow()
	lim := int64(5_000_000)
	uid, secret, kid := w.buyerKey(rich, keySpec{QuotaLimit: &lim, QuotaUsed: 1_200_000, Scope: []string{"only-this-model"}})
	w.exec(`UPDATE wallets SET gift = 3000000 WHERE user_id = $1`, uid)
	w.exec(`UPDATE api_keys SET quota_period = $2, period_limit_micros = 2000000, rpm_limit = 30, tpm_limit = 9000 WHERE id = $1`, kid, keyquota.PeriodMonth)
	mStart, mEnd := keyquota.PeriodBounds(keyquota.PeriodMonth, now)
	w.usage(usageRow{Call: "req_c1", User: uid, Key: kid, Model: "m-x", State: enum.BillingCharged, Cost: 700_000, At: mStart.Add(time.Hour)})
	w.usage(usageRow{Call: "req_c0", User: uid, Key: kid, Model: "m-x", State: enum.BillingCharged, Cost: 999_000, At: mStart.Add(-time.Hour)})

	r := w.do("GET", "/v1/credits", nil, bearer(secret))
	if r.Status != 200 {
		t.Fatalf("credits (model scope must not apply): %d %s", r.Status, r.Body)
	}
	var v struct {
		Object  string
		Key     struct{ ID, Name string }
		Balance struct {
			Cash      int64 `json:"cash_micros"`
			Gift      int64 `json:"gift_micros"`
			Available int64 `json:"available_micros"`
		}
		Quota struct {
			Lifetime QuotaView
			Period   *QuotaView
		}
		RateLimits struct{ RPM, TPM *int64 } `json:"rate_limits"`
	}
	if err := json.Unmarshal([]byte(r.Body), &v); err != nil {
		t.Fatal(err)
	}
	if v.Object != "credits" || v.Key.ID != ids.Format(ids.APIKey, kid) || v.Balance.Cash != rich || v.Balance.Gift != 3_000_000 || v.Balance.Available != rich+3_000_000 {
		t.Fatalf("balance: %s", r.Body)
	}
	if lt := v.Quota.Lifetime; lt.Limit == nil || *lt.Limit != lim || lt.Used != 1_200_000 || *lt.Remaining != 3_800_000 {
		t.Fatalf("lifetime: %s", r.Body)
	}
	p := v.Quota.Period
	if p == nil || p.Period != "month" || *p.Limit != 2_000_000 || p.Used != 700_000 || *p.Remaining != 1_300_000 || !p.ResetAt.Equal(mEnd) || !p.StartAt.Equal(mStart) {
		t.Fatalf("period: %s", r.Body)
	}
	if v.RateLimits.RPM == nil || *v.RateLimits.RPM != 30 || *v.RateLimits.TPM != 9000 {
		t.Fatalf("rate limits: %s", r.Body)
	}
	// 与 keyquota.PeriodUsage 同口径
	if u, _ := keyquota.PeriodUsage(w.ctx, w.pool, kid, now); u.UsedMicros != p.Used {
		t.Fatalf("keyquota %d vs credits %d", u.UsedMicros, p.Used)
	}

	// 不设任何额度：limit / remaining 为 null，period 为 null
	_, plain, _ := w.buyerKey(rich, keySpec{})
	r = w.do("GET", "/v1/credits", nil, bearer(plain))
	if r.Status != 200 || !strings.Contains(r.Body, `"lifetime":{"limit_micros":null,"used_micros":0,"remaining_micros":null}`) || !strings.Contains(r.Body, `"period":null`) {
		t.Fatalf("no quota: %d %s", r.Status, r.Body)
	}

	// 停用、过期、IP 白名单照常生效；无 Key 401
	w.exec(`UPDATE api_keys SET status = $2 WHERE id = $1`, kid, enum.KeyDisabled)
	if r := w.do("GET", "/v1/credits", nil, bearer(secret)); r.Status != 401 {
		t.Fatalf("disabled: %d", r.Status)
	}
	w.exec(`UPDATE api_keys SET status = $2, expires_at = now() - interval '1 minute' WHERE id = $1`, kid, enum.KeyEnabled)
	if r := w.do("GET", "/v1/credits", nil, bearer(secret)); r.Status != 401 {
		t.Fatalf("expired: %d", r.Status)
	}
	w.exec(`UPDATE api_keys SET expires_at = NULL WHERE id = $1`, kid)
	w.setAllowlist(kid, "203.0.113.0/24")
	if r := w.doFrom("192.0.2.1:1", "GET", "/v1/credits", nil, bearer(secret)); r.Status != 403 || r.code() != "ip_not_allowed" {
		t.Fatalf("allowlist: %d %s", r.Status, r.Body)
	}
	if r := w.doFrom("203.0.113.8:1", "GET", "/v1/credits", nil, bearer(secret)); r.Status != 200 {
		t.Fatalf("allowlist inside: %d %s", r.Status, r.Body)
	}
	if r := w.do("GET", "/v1/credits", nil, nil); r.Status != 401 {
		t.Fatalf("no key: %d", r.Status)
	}
	// x-api-key 不接受（只认 Bearer）
	if r := w.do("GET", "/v1/credits", nil, map[string]string{"x-api-key": plain}); r.Status != 401 {
		t.Fatalf("x-api-key: %d", r.Status)
	}

	// 轻量限速：本分钟已 60 次 → 429
	rk := redisx.Key("gw", "rpm", "keyinfo:"+ids.Encode(kid), fmt.Sprint(now.Unix()/60))
	t.Cleanup(func() { w.rdb.Del(context.Background(), rk) })
	w.rdb.Set(w.ctx, rk, keyInfoRPM, time.Minute)
	if r := w.doFrom("203.0.113.8:1", "GET", "/v1/credits", nil, bearer(secret)); r.Status != 429 || r.Header.Get("Retry-After") == "" {
		t.Fatalf("keyinfo rate: %d %s", r.Status, r.Body)
	}
	// 查询不计量：没有写 request_meters 计量流
	if n, _ := w.rdb.XLen(w.ctx, meterStream).Result(); n != 0 {
		t.Fatalf("query endpoints must not meter: %d", n)
	}
}

func TestA392Usage(t *testing.T) {
	w := newWorld(t)
	now := w.fixNow()
	uid, secret, kid := w.buyerKey(rich, keySpec{})
	_, otherID := w.key(uid, keySpec{}) // 同账号另一把 Key：不计入
	at := now.Add(-time.Hour)
	// m-a：一次请求网关重试两次（.1 失败、.2 成功），另一次成功；m-b：一次失败
	w.usage(usageRow{Call: "rq1.1", Base: "rq1", User: uid, Key: kid, Model: "m-a", State: enum.BillingFailed, At: at})
	w.usage(usageRow{Call: "rq1.2", Base: "rq1", User: uid, Key: kid, Model: "m-a", State: enum.BillingCharged, Cost: 300, In: 10, Out: 20, At: at})
	w.usage(usageRow{Call: "rq2", Base: "rq2", User: uid, Key: kid, Model: "m-a", State: enum.BillingCharged, Cost: 200, In: 5, Out: 5, At: at})
	w.usage(usageRow{Call: "rq3", Base: "rq3", User: uid, Key: kid, Model: "m-b", State: enum.BillingFailed, At: at})
	w.usage(usageRow{Call: "rq4", Base: "rq4", User: uid, Key: otherID, Model: "m-a", State: enum.BillingCharged, Cost: 9999, At: at})
	w.usage(usageRow{Call: "rq5", Base: "rq5", User: uid, Key: kid, Model: "m-a", State: enum.BillingCharged, Cost: 7777, At: now.AddDate(0, 0, -40)})

	r := w.do("GET", "/v1/usage", nil, bearer(secret))
	if r.Status != 200 {
		t.Fatalf("usage: %d %s", r.Status, r.Body)
	}
	var v struct {
		Object     string
		Start, End string
		Totals     UsageLine
		Models     []UsageLine
	}
	_ = json.Unmarshal([]byte(r.Body), &v)
	today := now.In(clock.Shanghai).Format("2006-01-02")
	if v.Object != "usage" || v.End != today || len(v.Models) != 2 {
		t.Fatalf("shape: %s", r.Body)
	}
	if v.Totals.Requests != 3 || v.Totals.Succeeded != 2 || v.Totals.CostMicros != 500 || v.Totals.InTokens != 15 || v.Totals.OutTokens != 25 {
		t.Fatalf("totals: %+v", v.Totals)
	}
	if v.Models[0].Model != "m-a" || v.Models[0].Requests != 2 || v.Models[0].CostMicros != 500 || v.Models[1].Model != "m-b" || v.Models[1].Succeeded != 0 {
		t.Fatalf("models: %+v", v.Models)
	}
	if r := w.do("GET", "/v1/usage?start=2026-01-01&end=2026-03-01", nil, bearer(secret)); r.Status != 400 || r.code() != "invalid_request" {
		t.Fatalf("range > 31 days: %d %s", r.Status, r.Body)
	}
}

func TestA392Generation(t *testing.T) {
	w := newWorld(t)
	l := w.simpleModel("m-gen", "ok")
	now := w.fixNow()
	uid, secret, kid := w.buyerKey(rich, keySpec{})
	_, otherSecret, _ := w.buyerKey(rich, keySpec{})
	at := now.Add(-time.Minute)
	w.usage(usageRow{Call: "gq1.1", Base: "gq1", User: uid, Key: kid, Model: "m-gen", State: enum.BillingFailed, At: at.Add(-time.Second)})
	w.usage(usageRow{Call: "gq1.2", Base: "gq1", User: uid, Key: kid, Listing: l.ID, Model: "m-gen", State: enum.BillingCharged, Cost: 4321,
		In: 11, Out: 22, ClientReq: "my-trace-1", Tag: "team-a", At: at})

	get := func(sec, id string) resp {
		return w.do("GET", "/v1/generation?id="+url.QueryEscape(id), nil, bearer(sec))
	}
	for _, id := range []string{"gq1", "gq1.1", "my-trace-1"} {
		r := get(secret, id)
		if r.Status != 200 {
			t.Fatalf("%s: %d %s", id, r.Status, r.Body)
		}
		var g Generation
		_ = json.Unmarshal([]byte(r.Body), &g)
		if g.ID != "gq1" || g.Model != "m-gen" || g.Listing == nil || *g.Listing != l.Short || g.Status != "success" || g.CostMicros == nil ||
			*g.CostMicros != 4321 || g.InTokens != 11 || g.OutTokens != 22 || g.Attempts != 2 || g.Tag == nil || *g.Tag != "team-a" ||
			g.LatencyMs == nil || *g.LatencyMs != 1234 || g.ClientRequestID == nil || *g.ClientRequestID != "my-trace-1" || g.CallType != "chat.completions" {
			t.Fatalf("%s: %s", id, r.Body)
		}
	}
	// 已入账的请求，尝试次数以网关计量记录为准（失败的中间尝试入账时不写 usage_records）
	w.usage(usageRow{Call: "gq2.3", Base: "gq2", User: uid, Key: kid, Listing: l.ID, Model: "m-gen", State: enum.BillingCharged, Cost: 1, At: at})
	for i, rid := range []string{"gq2", "gq2.2", "gq2.3"} {
		w.exec(`INSERT INTO request_meters (request_id, base_request_id, attempt, model_code, listing_id, created_at, started_at, ended_at, call_type,
				is_stream, status_code, user_id, api_key_id, billed_at)
			VALUES ($1, 'gq2', $2, 'm-gen', $3, $4, $4, $4, 1, false, 200, $5, $6, $4)`, rid, i, l.ID, at.Add(time.Duration(i-3)*time.Second), uid, kid)
	}
	if r := get(secret, "gq2"); r.Status != 200 || !strings.Contains(r.Body, `"attempts":3`) {
		t.Fatalf("billed attempts from meters: %d %s", r.Status, r.Body)
	}
	// 「还没入账」的回退查询只看最近 24 小时的计量记录
	w.exec(`INSERT INTO request_meters (request_id, base_request_id, attempt, model_code, listing_id, created_at, started_at, ended_at, call_type,
			is_stream, status_code, user_id, api_key_id, client_request_id)
		VALUES ('oq1', 'oq1', 0, 'm-gen', $1, $2, $2, $2, 1, false, 200, $3, $4, 'trace-old')`, l.ID, now.Add(-48*time.Hour), uid, kid)
	if r := get(secret, "trace-old"); r.Status != 404 {
		t.Fatalf("old pending lookup must be bounded: %d %s", r.Status, r.Body)
	}
	// 别的 Key 查不到
	if r := get(otherSecret, "gq1"); r.Status != 404 || r.code() != "not_found" {
		t.Fatalf("other key: %d %s", r.Status, r.Body)
	}
	if r := get(secret, ""); r.Status != 400 {
		t.Fatalf("missing id: %d", r.Status)
	}
	// 还没入账：从网关计量记录返回 pending
	w.exec(`INSERT INTO request_meters (request_id, base_request_id, attempt, model_code, listing_id, created_at, started_at, ended_at, call_type,
			is_stream, status_code, user_id, api_key_id, in_count, out_count, upstream_in, upstream_out, client_request_id)
		VALUES ('pq1', 'pq1', 0, 'm-gen', $1, $2, $2, $3, 2, true, 200, $4, $5, 7, 8, 9, 10, 'trace-p')`, l.ID, at, at.Add(500*time.Millisecond), uid, kid)
	r := get(secret, "trace-p")
	var g Generation
	_ = json.Unmarshal([]byte(r.Body), &g)
	if r.Status != 200 || g.Status != "pending" || g.ID != "pq1" || g.CostMicros != nil || g.InTokens != 9 || g.OutTokens != 10 ||
		g.LatencyMs == nil || *g.LatencyMs != 500 || g.CallType != "messages" || !g.Stream {
		t.Fatalf("pending: %d %s", r.Status, r.Body)
	}
}
