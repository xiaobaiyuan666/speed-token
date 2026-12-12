package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

const (
	opID    int64 = 1001
	op2ID   int64 = 1002
	superID int64 = 2001
	super2  int64 = 2002
)

type resp struct {
	Code int
	Body map[string]any
	Raw  string
}

func (r resp) errCode() string {
	if e, ok := r.Body["error"].(map[string]any); ok {
		s, _ := e["code"].(string)
		return s
	}
	return ""
}

func do(t *testing.T, h http.Handler, ctx context.Context, method, path string, body any, pathVals map[string]string) resp {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd).WithContext(ctx)
	for k, v := range pathVals {
		req.SetPathValue(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	out := resp{Code: rec.Code, Raw: rec.Body.String()}
	_ = json.Unmarshal(rec.Body.Bytes(), &out.Body)
	return out
}

func setup(t *testing.T) (*app.Deps, *adminModels, *adminEndpoints) {
	d, _ := testfx.Deps(t, time.Now().UTC())
	return d, &adminModels{d: d}, &adminEndpoints{d: d}
}

func opCtx() context.Context {
	return testfx.StaffCtx(context.Background(), opID, enum.RoleOperator)
}

func validModel(code string) map[string]any {
	return map[string]any{
		"model_code": code, "display_name": "Test " + code, "vendor": "OpenAI", "origin": "overseas",
		"ref_price_in_micros_per_m": 18_000_000, "ref_price_out_micros_per_m": 72_000_000,
		"ref_currency": "USD", "ref_fx_rate": "7.2", "ref_date": "2026-11-01", "ref_source": "官网",
		"count_method": "tokenizer", "tokenizer": "o200k_base", "aliases": []string{code + "-2024"},
		"context_length": 128000, "max_output_tokens": 16384, "capabilities": map[string]bool{"stream": true, "messages_native": false},
	}
}

func TestModelCreateAndValidation(t *testing.T) {
	d, m, _ := setup(t)
	create := httpx.Handle(m.create)
	ctx := opCtx()

	r := do(t, create, ctx, "POST", "/api/admin/models", validModel("gpt-x"), nil)
	if r.Code != 201 {
		t.Fatalf("create: %d %s", r.Code, r.Raw)
	}
	if r.Body["origin"] != "overseas" || r.Body["count_method"] != "tokenizer" || r.Body["status"] != "enabled" {
		t.Fatalf("enum codes: %v", r.Body)
	}
	// 缓存价缺省等于输入价；指导价缺省等于参考价；低余额阈值 = 16384 × 参考输出价
	if r.Body["ref_price_cache_read_micros_per_m"].(float64) != 18_000_000 || r.Body["guide_price_out_micros_per_m"].(float64) != 72_000_000 ||
		r.Body["guide_price_is_default"] != true || r.Body["ref_fx_rate"] != "7.2" {
		t.Fatalf("defaults: %v", r.Body)
	}
	if r.Body["low_balance_threshold_micros"].(float64) != 16384*72 {
		t.Fatalf("low balance: %v", r.Body["low_balance_threshold_micros"])
	}
	// 对话模型没有基线也可上架（首个上架采集）
	if r.Body["listable"] != true || r.Body["meter_rebill"] != false {
		t.Fatalf("chat model without baseline is listable (first-listing collect): %v", r.Body)
	}
	// 上限 = 参考价 × 1.0，下限 = 参考价 × 0.2
	if r.Body["price_cap_in_micros_per_m"].(float64) != 18_000_000 || r.Body["price_floor_out_micros_per_m"].(float64) != 14_400_000 {
		t.Fatalf("limits: %v", r.Body)
	}

	cases := []struct {
		name string
		mut  func(map[string]any)
		code int
		ec   string
	}{
		{"dup code", func(b map[string]any) { b["aliases"] = []string{} }, 409, "conflict"},
		{"alias used", func(b map[string]any) { b["model_code"] = "gpt-y"; b["aliases"] = []string{"gpt-x-2024"} }, 409, "conflict"},
		{"alias equals other code", func(b map[string]any) { b["model_code"] = "gpt-z"; b["aliases"] = []string{"gpt-x"} }, 409, "conflict"},
		{"bad code", func(b map[string]any) { b["model_code"] = "__verify"; b["aliases"] = nil }, 400, "invalid_request"},
		{"code with @", func(b map[string]any) { b["model_code"] = "a@b"; b["aliases"] = nil }, 400, "invalid_request"},
		{"usd without fx", func(b map[string]any) { b["model_code"] = "m1"; b["aliases"] = nil; delete(b, "ref_fx_rate") }, 400, "invalid_request"},
		{"cny with fx", func(b map[string]any) { b["model_code"] = "m2"; b["aliases"] = nil; b["ref_currency"] = "CNY" }, 400, "invalid_request"},
		{"tokenizer missing", func(b map[string]any) { b["model_code"] = "m3"; b["aliases"] = nil; delete(b, "tokenizer") }, 400, "invalid_request"},
		{"rebill on create", func(b map[string]any) { b["model_code"] = "m4"; b["aliases"] = nil; b["meter_rebill"] = true }, 400, "invalid_request"},
		{"cap < floor", func(b map[string]any) {
			b["model_code"] = "m5"
			b["aliases"] = nil
			b["cap_ratio_ppm"] = 100000
			b["floor_ratio_ppm"] = 200000
		}, 400, "invalid_request"},
		{"bad origin", func(b map[string]any) { b["model_code"] = "m6"; b["aliases"] = nil; b["origin"] = "mars" }, 400, "invalid_request"},
		// 对外来源只写短标签，网址与待办字样进内部备注
		{"ref_source url", func(b map[string]any) {
			b["model_code"] = "m6a"
			b["aliases"] = nil
			b["ref_source"] = "官网 https://x.com/p"
		}, 400, "invalid_request"},
		{"ref_source domain", func(b map[string]any) {
			b["model_code"] = "m6b"
			b["aliases"] = nil
			b["ref_source"] = "api.example.com 价格"
		}, 400, "invalid_request"},
		{"ref_source todo", func(b map[string]any) {
			b["model_code"] = "m6c"
			b["aliases"] = nil
			b["ref_source"] = "官网（与官方价页核对后再改）"
		}, 400, "invalid_request"},
		{"missing vendor", func(b map[string]any) { b["model_code"] = "m7"; b["aliases"] = nil; delete(b, "vendor") }, 400, "invalid_request"},
		{"max out > ctx", func(b map[string]any) { b["model_code"] = "m8"; b["aliases"] = nil; b["max_output_tokens"] = 999999999 }, 400, "invalid_request"},
		{"baseline on create", func(b map[string]any) { b["model_code"] = "m9"; b["aliases"] = nil; b["baseline_version"] = "v1" }, 400, "invalid_request"},
		{"unknown field", func(b map[string]any) { b["model_code"] = "m10"; b["aliases"] = nil; b["foo"] = 1 }, 400, "invalid_request"},
		{"negative price", func(b map[string]any) {
			b["model_code"] = "m11"
			b["aliases"] = nil
			b["ref_price_in_micros_per_m"] = -1
		}, 400, "invalid_request"},
	}
	for _, c := range cases {
		b := validModel("gpt-x")
		c.mut(b)
		r := do(t, create, ctx, "POST", "/api/admin/models", b, nil)
		if r.Code != c.code || r.errCode() != c.ec {
			t.Errorf("%s: %d %s", c.name, r.Code, r.Raw)
		}
	}

	// Resolve：统一模型名、别名；停用后找不到
	if code, err := Resolve(context.Background(), d.DB, "gpt-x-2024"); err != nil || code != "gpt-x" {
		t.Fatalf("resolve alias: %q %v", code, err)
	}
	if _, err := Resolve(context.Background(), d.DB, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("resolve unknown: %v", err)
	}
	var audits int
	_ = d.DB.QueryRow(context.Background(), `SELECT count(*) FROM audit_logs WHERE action = 'catalog.model_create'`).Scan(&audits)
	if audits != 1 {
		t.Fatalf("audit rows %d", audits)
	}
}

func TestModelPatch(t *testing.T) {
	d, m, _ := setup(t)
	ctx := opCtx()
	bg := context.Background()
	testfx.Model(t, d.DB, "deepseek-chat", "DeepSeek", enum.OriginDomestic, 2_000_000, 8_000_000)
	patch := httpx.Handle(m.patch)
	pv := map[string]string{"code": "deepseek-chat"}

	r := do(t, patch, ctx, "PATCH", "/x", map[string]any{"ref_price_out_micros_per_m": 9_000_000, "filing_no": "备案-1",
		"guide_price_in_micros_per_m": 1_900_000, "aliases": []string{"deepseek-v3"}, "meter_rebill": true}, pv)
	if r.Code != 200 || r.Body["ref_price_out_micros_per_m"].(float64) != 9_000_000 || r.Body["filing_no"] != "备案-1" ||
		r.Body["guide_price_in_micros_per_m"].(float64) != 1_900_000 || r.Body["guide_price_out_micros_per_m"].(float64) != 9_000_000 ||
		r.Body["meter_rebill"] != true || r.Body["listable"] != true {
		t.Fatalf("patch: %d %s", r.Code, r.Raw)
	}
	// 没有在售挂牌：低余额阈值按参考输出价重算
	if r.Body["low_balance_threshold_micros"].(float64) != 16384*9 {
		t.Fatalf("low balance %v", r.Body["low_balance_threshold_micros"])
	}
	// 显式 null 清空可空字段
	r = do(t, patch, ctx, "PATCH", "/x", map[string]any{"filing_no": nil, "guide_price_in_micros_per_m": nil}, pv)
	if r.Code != 200 || r.Body["filing_no"] != nil || r.Body["guide_price_is_default"] != true {
		t.Fatalf("clear: %s", r.Raw)
	}
	if r := do(t, patch, ctx, "PATCH", "/x", map[string]any{"model_code": "other"}, pv); r.Code != 400 {
		t.Fatalf("immutable code: %s", r.Raw)
	}
	if r := do(t, patch, ctx, "PATCH", "/x", map[string]any{"baseline_version": "v9"}, pv); r.Code != 400 {
		t.Fatalf("unknown baseline: %s", r.Raw)
	}
	if r := do(t, patch, ctx, "PATCH", "/x", map[string]any{"status": "disabled"}, map[string]string{"code": "nope"}); r.Code != 404 {
		t.Fatalf("404: %s", r.Raw)
	}

	// 有在售挂牌：低余额阈值按最高挂牌输出价；不能停用、不能清空基线
	s := testfx.Seller(t, d.DB, enum.KYCEnterprise, false)
	a := testfx.Asset(t, d.DB, s, "A", "relay.example.com", false)
	testfx.Listing(t, d.DB, a, testfx.ListingOpt{Model: "deepseek-chat", PriceIn: 1_800_000, PriceOut: 12_000_000})
	a2 := testfx.Asset(t, d.DB, s, "B", "relay2.example.com", false)
	testfx.Listing(t, d.DB, a2, testfx.ListingOpt{Model: "deepseek-chat", PriceIn: 1_800_000, PriceOut: 20_000_000, Status: enum.ListingPaused})
	th, err := RecalcLowBalanceThreshold(bg, d.DB, "deepseek-chat", time.Now())
	if err != nil || th != money.Micros(16384*12) {
		t.Fatalf("recalc %v %v", th, err)
	}
	if r := do(t, patch, ctx, "PATCH", "/x", map[string]any{"status": "disabled"}, pv); r.Code != 409 {
		t.Fatalf("disable with listings: %s", r.Raw)
	}
	if r := do(t, patch, ctx, "PATCH", "/x", map[string]any{"baseline_version": nil}, pv); r.Code != 409 {
		t.Fatalf("clear baseline with listings: %s", r.Raw)
	}
	// 停用后 Resolve 不认
	if _, err := d.DB.Exec(bg, `UPDATE listings SET status = $1, pause_reason = 'seller' WHERE model_code = 'deepseek-chat'`, enum.ListingPaused); err != nil {
		t.Fatal(err)
	}
	if r := do(t, patch, ctx, "PATCH", "/x", map[string]any{"status": "disabled", "reason": "律师意见"}, pv); r.Code != 200 || r.Body["listable"] != false {
		t.Fatalf("disable: %s", r.Raw)
	}
	if _, err := Resolve(bg, d.DB, "deepseek-v3"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("resolve disabled: %v", err)
	}
	// SetBaselineVersion：只认已登记的版本
	if err := SetBaselineVersion(bg, d.DB, "deepseek-chat", "v2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("set unknown baseline: %v", err)
	}
	gi, gout := money.UnitPrice(1_700_000), money.UnitPrice(7_000_000)
	if err := SetGuidePrice(bg, d.DB, "deepseek-chat", &gi, &gout); err != nil {
		t.Fatal(err)
	}
	if mm, _ := Get(bg, d.DB, "deepseek-chat"); mm == nil || *mm.GuidePriceIn != gi {
		t.Fatal("guide price")
	}
	if err := SetGuidePrice(bg, d.DB, "nope", nil, nil); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	// list：分页与筛选
	list := httpx.Handle(m.list)
	r = do(t, list, ctx, "GET", "/api/admin/models?status=disabled", nil, nil)
	if r.Code != 200 || r.Body["total"].(float64) != 1 {
		t.Fatalf("list: %s", r.Raw)
	}
	if r := do(t, list, ctx, "GET", "/api/admin/models?status=bogus", nil, nil); r.Code != 400 {
		t.Fatalf("list bad status: %s", r.Raw)
	}
}

func TestPriceLimits(t *testing.T) {
	m := &Model{RefPriceIn: 21_600_000, RefPriceOut: 108_000_000, RefPriceCacheRead: 2_160_000, CapRatioPPM: 1_000_000, FloorRatioPPM: 200_000}
	l, err := m.PriceLimits()
	if err != nil || l.CapIn != 21_600_000 || l.FloorIn != 4_320_000 || l.FloorOut != 21_600_000 || l.FloorCacheRead != 432_000 {
		t.Fatalf("%+v %v", l, err)
	}
	m.CapRatioPPM = 1_234_567
	l, _ = m.PriceLimits()
	if l.CapIn != 26_666_647 { // 21.6e6 × 1.234567 = 26,666,647.2 → 四舍五入
		t.Fatalf("round: %d", l.CapIn)
	}
	if !ValidModelCode("gpt-4.1") || ValidModelCode("_x") || ValidModelCode("A") || ValidModelCode("") {
		t.Fatal("ValidModelCode")
	}
	if NormalizeHost(" API.OpenAI.com. ") != "api.openai.com" {
		t.Fatal("NormalizeHost")
	}
	for h, ok := range map[string]bool{"api.openai.com": true, "localhost": false, "1.2.3.4": false, "*.openai.com": false,
		"api.openai.com:443": false, "a..b": false, "x.123": false} {
		if validHost(h) != ok {
			t.Errorf("validHost(%q) != %v", h, ok)
		}
	}
}

func TestEndpointReviewFlow(t *testing.T) {
	d, _, e := setup(t)
	bg := context.Background()
	testfx.Model(t, d.DB, "gpt-4o", "OpenAI", enum.OriginOverseas, 18_000_000, 72_000_000)
	create, patch, review, list := httpx.Handle(e.create), httpx.Handle(e.patch), httpx.Handle(e.review), httpx.Handle(e.list)
	op := opCtx()
	sup := testfx.StaffCtx(bg, superID, enum.RoleSuper)
	// 显示名：运营设了 display_name，超管没设 → 用 username
	if _, err := d.DB.Exec(bg, `INSERT INTO staff (id, username, password_hash, role, display_name) VALUES ($1, 'op1', 'x', 1, '运营小王'), ($2, 'super1', 'x', 3, NULL)`,
		opID, superID); err != nil {
		t.Fatal(err)
	}

	body := map[string]any{"vendor": "OpenAI", "host": "API.OpenAI.com", "protocol": "openai", "api_base": "https://api.openai.com/v1/", "model_codes": []string{"gpt-4o"}}
	r := do(t, create, op, "POST", "/api/admin/endpoints", body, nil)
	if r.Code != 201 || r.Body["status"] != "pending_review" || r.Body["host"] != "api.openai.com" || r.Body["api_base"] != "https://api.openai.com/v1" ||
		r.Body["provider_prefix"] != "openai" {
		t.Fatalf("create: %d %s", r.Code, r.Raw)
	}
	id := r.Body["id"].(string)
	pv := map[string]string{"id": id}
	pending := r.Body["pending"].(map[string]any)
	if pending["action"] != "create" || pending["requested_by"] != ids.Format(ids.Staff, opID) || pending["requested_by_name"] != "运营小王" ||
		r.Body["created_by_name"] != "运营小王" || r.Body["reviewed_by_name"] != nil {
		t.Fatalf("pending: %v", pending)
	}
	// 待复核期间不算官方直连
	if ep, err := OfficialEndpointFor(bg, d.DB, "api.openai.com", 0); err != nil || ep != nil {
		t.Fatalf("pending endpoint matched: %v %v", ep, err)
	}
	// 重复主机 + 协议
	if r := do(t, create, op, "POST", "/api/admin/endpoints", body, nil); r.Code != 409 {
		t.Fatalf("dup: %s", r.Raw)
	}
	// 校验
	for name, b := range map[string]map[string]any{
		"http":          {"vendor": "X", "host": "x.example.com", "protocol": "openai", "api_base": "http://x.example.com"},
		"host mismatch": {"vendor": "X", "host": "x.example.com", "protocol": "openai", "api_base": "https://y.example.com"},
		"wildcard":      {"vendor": "X", "host": "*.example.com", "protocol": "openai", "api_base": "https://x.example.com"},
		"unknown model": {"vendor": "X", "host": "x.example.com", "protocol": "openai", "api_base": "https://x.example.com", "model_codes": []string{"nope"}},
		"status given":  {"vendor": "X", "host": "x.example.com", "protocol": "openai", "api_base": "https://x.example.com", "status": "enabled"},
		"missing host":  {"vendor": "X", "protocol": "openai", "api_base": "https://x.example.com"},
	} {
		if r := do(t, create, op, "POST", "/api/admin/endpoints", b, nil); r.Code != 400 {
			t.Errorf("%s: %d %s", name, r.Code, r.Raw)
		}
	}
	// 待复核的新增不能再改
	if r := do(t, patch, op, "PATCH", "/x", map[string]any{"vendor": "OpenAI Inc"}, pv); r.Code != 409 {
		t.Fatalf("patch pending: %s", r.Raw)
	}
	// 发起人不能复核自己（超管自己发起的也一样）
	if r := do(t, review, testfx.StaffCtx(bg, opID, enum.RoleSuper), "POST", "/x", map[string]any{"decision": "approve"}, pv); r.Code != 403 {
		t.Fatalf("self review: %s", r.Raw)
	}
	if r := do(t, review, sup, "POST", "/x", map[string]any{"decision": "reject"}, pv); r.Code != 400 {
		t.Fatalf("reject without note: %s", r.Raw)
	}
	r = do(t, review, sup, "POST", "/x", map[string]any{"decision": "approve", "note": "ok"}, pv)
	if r.Code != 200 || r.Body["status"] != "enabled" || r.Body["pending"] != nil || r.Body["reviewed_by"] != ids.Format(ids.Staff, superID) ||
		r.Body["reviewed_by_name"] != "super1" {
		t.Fatalf("approve: %s", r.Raw)
	}
	if r := do(t, review, sup, "POST", "/x", map[string]any{"decision": "approve"}, pv); r.Code != 409 {
		t.Fatalf("nothing pending: %s", r.Raw)
	}
	// 只看主机名完全一致：子域名、带端口都不算
	ep, err := OfficialEndpointFor(bg, d.DB, "API.openai.com.", enum.ProtocolAnthropic)
	if err != nil || ep == nil || ep.ProviderPrefix != "openai" {
		t.Fatalf("match: %v %v", ep, err)
	}
	if ep, _ := OfficialEndpointFor(bg, d.DB, "eu.api.openai.com", 0); ep != nil {
		t.Fatal("suffix match must not count")
	}
	if hosts, _ := EnabledHosts(bg, d.DB); len(hosts) != 1 || hosts[0] != "api.openai.com" {
		t.Fatalf("hosts %v", hosts)
	}
	if eps, _ := EndpointsForModel(bg, d.DB, "gpt-4o"); len(eps) != 1 {
		t.Fatalf("for model %d", len(eps))
	}

	// 修改（停用）：只写 pending，业务列不变；第二个变更 409；驳回后丢弃
	r = do(t, patch, op, "PATCH", "/x", map[string]any{"status": "disabled", "reason": "律师意见"}, pv)
	if r.Code != 200 || r.Body["status"] != "enabled" || r.Body["pending"].(map[string]any)["changes"].([]any)[0] != "status" {
		t.Fatalf("patch disable: %s", r.Raw)
	}
	if r := do(t, patch, testfx.StaffCtx(bg, op2ID, enum.RoleOperator), "PATCH", "/x", map[string]any{"vendor": "Z"}, pv); r.Code != 409 {
		t.Fatalf("second pending: %s", r.Raw)
	}
	if ep, _ := OfficialEndpointFor(bg, d.DB, "api.openai.com", 0); ep == nil {
		t.Fatal("still enabled before review")
	}
	r = do(t, review, sup, "POST", "/x", map[string]any{"decision": "reject", "note": "继续收录"}, pv)
	if r.Code != 200 || r.Body["status"] != "enabled" || r.Body["pending"] != nil {
		t.Fatalf("reject update: %s", r.Raw)
	}
	if r := do(t, patch, op, "PATCH", "/x", map[string]any{"vendor": "OpenAI"}, pv); r.Code != 400 {
		t.Fatalf("no change: %s", r.Raw)
	}
	r = do(t, patch, op, "PATCH", "/x", map[string]any{"status": "disabled"}, pv)
	if r.Code != 200 {
		t.Fatal(r.Raw)
	}
	r = do(t, review, testfx.StaffCtx(bg, super2, enum.RoleSuper), "POST", "/x", map[string]any{"decision": "approve"}, pv)
	if r.Code != 200 || r.Body["status"] != "disabled" {
		t.Fatalf("approve disable: %s", r.Raw)
	}
	if ep, _ := OfficialEndpointFor(bg, d.DB, "api.openai.com", 0); ep != nil {
		t.Fatal("disabled endpoint matched")
	}

	// 驳回新增 → 停用
	r = do(t, create, op, "POST", "/api/admin/endpoints", map[string]any{"vendor": "Anthropic", "host": "api.anthropic.com", "protocol": "anthropic", "api_base": "https://api.anthropic.com"}, nil)
	id2 := r.Body["id"].(string)
	r = do(t, review, sup, "POST", "/x", map[string]any{"decision": "reject", "note": "主机不对"}, map[string]string{"id": id2})
	if r.Code != 200 || r.Body["status"] != "disabled" || r.Body["review_note"] != "主机不对" {
		t.Fatalf("reject create: %s", r.Raw)
	}
	// 列表：待复核排前
	_ = do(t, patch, op, "PATCH", "/x", map[string]any{"status": "enabled"}, map[string]string{"id": id2})
	r = do(t, list, op, "GET", "/api/admin/endpoints?pending=true", nil, nil)
	if r.Code != 200 || r.Body["total"].(float64) != 1 {
		t.Fatalf("list pending: %s", r.Raw)
	}
	if it := r.Body["items"].([]any)[0].(map[string]any); it["reviewed_by_name"] != "super1" || it["pending"].(map[string]any)["requested_by_name"] != "运营小王" {
		t.Fatalf("list names: %v", it)
	}
	var n int
	_ = d.DB.QueryRow(bg, `SELECT count(*) FROM audit_logs WHERE action IN ('catalog.endpoint_request', 'catalog.endpoint_review')`).Scan(&n)
	if n != 9 {
		t.Fatalf("audit rows %d", n)
	}
	if r := do(t, patch, op, "PATCH", "/x", map[string]any{"vendor": "x"}, map[string]string{"id": "ofe_zzzz"}); r.Code != 404 {
		t.Fatalf("bad id: %s", r.Raw)
	}
}

// 单管理员模式下新增、修改发起即生效（复核人记为发起人，审计 approval.one_step），校验照旧在发起时做。
func TestEndpointOneStep(t *testing.T) {
	d, _, e := setup(t)
	bg := context.Background()
	testfx.Model(t, d.DB, "gpt-4o", "OpenAI", enum.OriginOverseas, 18_000_000, 72_000_000)
	if _, err := d.DB.Exec(bg, `UPDATE system_settings SET value = 'true' WHERE key = 'approval_single_admin'`); err != nil {
		t.Fatal(err)
	}
	create, patch := httpx.Handle(e.create), httpx.Handle(e.patch)
	op := opCtx()
	body := map[string]any{"vendor": "OpenAI", "host": "api.openai.com", "protocol": "openai", "api_base": "https://api.openai.com/v1", "model_codes": []string{"gpt-4o"}}
	r := do(t, create, op, "POST", "/api/admin/endpoints", body, nil)
	if r.Code != 201 || r.Body["status"] != "enabled" || r.Body["pending"] != nil {
		t.Fatalf("one-step create: %d %s", r.Code, r.Raw)
	}
	if ep, err := OfficialEndpointFor(bg, d.DB, "api.openai.com", 0); err != nil || ep == nil {
		t.Fatalf("enabled endpoint should match: %v %v", ep, err)
	}
	id := r.Body["id"].(string)
	if r := do(t, create, op, "POST", "/api/admin/endpoints", map[string]any{"vendor": "X", "host": "x.example.com", "protocol": "openai",
		"api_base": "http://x.example.com"}, nil); r.Code != 400 {
		t.Fatalf("one-step still validates: %s", r.Raw)
	}
	r = do(t, patch, op, "PATCH", "/x", map[string]any{"status": "disabled"}, map[string]string{"id": id})
	if r.Code != 200 || r.Body["status"] != "disabled" || r.Body["pending"] != nil {
		t.Fatalf("one-step patch: %d %s", r.Code, r.Raw)
	}
	var n int
	_ = d.DB.QueryRow(bg, `SELECT count(*) FROM audit_logs WHERE action = 'approval.one_step' AND object_type = 'official_endpoint'`).Scan(&n)
	if n != 2 {
		t.Fatalf("one-step audit %d", n)
	}
}

// 并发发起：同一端点同时两个变更，只有一个成功（行锁 + 「同时只有一个 pending」）。
func TestEndpointConcurrentRequests(t *testing.T) {
	d, _, e := setup(t)
	bg := context.Background()
	id := testfx.Endpoint(t, d.DB, "api.deepseek.com", enum.ProtocolOpenAI)
	patch := httpx.Handle(e.patch)
	pv := map[string]string{"id": ids.Format(ids.Endpoint, id)}
	var wg sync.WaitGroup
	codes := make([]int, 8)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := do(t, patch, testfx.StaffCtx(bg, int64(3000+i), enum.RoleOperator), "PATCH", "/x",
				map[string]any{"vendor": "DeepSeek " + string(rune('A'+i)), "api_base": "https://api.deepseek.com/v1"}, pv)
			codes[i] = r.Code
		}(i)
	}
	wg.Wait()
	ok, conflict := 0, 0
	for _, c := range codes {
		switch c {
		case 200:
			ok++
		case 409:
			conflict++
		}
	}
	if ok != 1 || conflict != len(codes)-1 {
		t.Fatalf("codes %v", codes)
	}
}
