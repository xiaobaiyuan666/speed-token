package gateway

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 方案：鉴权阶段被拒、已认出 Key 的请求写拒绝日志（异步）；同一 Key + 错误码每分钟逐条写 3 条，其余累加到最后一条。
// Key 不存在的不写。错误体带 help。
func TestRejectionLogAndHelp(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-rej", "ok")
	uid, disabled, kid := w.buyerKey(rich, keySpec{Status: enum.KeyDisabled})
	body := chatBody("m-rej", nil)
	var first string
	for i := 0; i < 5; i++ {
		r := w.do("POST", "/v1/chat/completions", body, bearer(disabled))
		if r.Status != 401 || r.code() != "invalid_api_key" {
			t.Fatalf("disabled: %d %s", r.Status, r.Body)
		}
		if i == 0 {
			first = r.Header.Get("X-ST-Request-Id")
			var v struct {
				Error struct{ Help string } `json:"error"`
			}
			_ = json.Unmarshal([]byte(r.Body), &v)
			if v.Error.Help != "/buy/keys" {
				t.Fatalf("help: %s", r.Body)
			}
		}
	}
	w.do("POST", "/v1/chat/completions", body, bearer("sk-st-not-exists"))
	var n, rep int
	var code, msg string
	for i := 0; i < 40; i++ {
		_ = w.pool.QueryRow(w.ctx, `SELECT count(*) FROM gateway_rejections WHERE user_id = $1`, uid).Scan(&n)
		if n == 3 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if n != 3 {
		t.Fatalf("rows %d want 3", n)
	}
	if err := w.pool.QueryRow(w.ctx, `SELECT error_code, message FROM gateway_rejections WHERE request_id = $1 AND api_key_id = $2`, first, kid).Scan(&code, &msg); err != nil ||
		code != "invalid_api_key" || !strings.Contains(msg, "停用") {
		t.Fatalf("first row %v %s %s", err, code, msg)
	}
	// 超出的 2 次在分钟过去后累加到最后一条
	w.g.setNow(func() time.Time { return time.Now().Add(2 * time.Minute) })
	w.g.rejs.flushStale()
	for i := 0; i < 40; i++ {
		_ = w.pool.QueryRow(w.ctx, `SELECT COALESCE(sum(repeat_count), 0) FROM gateway_rejections WHERE user_id = $1`, uid).Scan(&rep)
		if rep == 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if rep != 2 {
		t.Fatalf("repeat %d want 2", rep)
	}
	var total int
	_ = w.pool.QueryRow(w.ctx, `SELECT count(*) FROM gateway_rejections`).Scan(&total)
	if total != 3 {
		t.Fatalf("unknown key must not be logged: %d", total)
	}
	// 清理：拒绝日志（含 IP、请求 ID）按元数据日志下限保留 190 天——8 天前的不删，191 天前的删掉
	w.exec(`UPDATE gateway_rejections SET created_at = now() - interval '8 days' WHERE request_id = $1`, first)
	if d, err := CleanupRejections(w.ctx, w.pool, time.Now()); err != nil || d != 0 {
		t.Fatalf("cleanup within 190 days %d %v", d, err)
	}
	w.exec(`UPDATE gateway_rejections SET created_at = now() - interval '191 days' WHERE request_id = $1`, first)
	if d, err := CleanupRejections(w.ctx, w.pool, time.Now()); err != nil || d != 1 {
		t.Fatalf("cleanup %d %v", d, err)
	}
}

// 方案：立即试调——进程内调一次 /v1/chat/completions，按正常流程计量；只能试调自己的 Key；错误给改法与 help。
func TestTryKey(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-try", "ok")
	w.exec(`UPDATE system_settings SET value = '2' WHERE key = 'key_try_hourly_limit'`)
	uid, secret, _ := w.buyerKey(rich, keySpec{})
	ck, csrf := w.session(uid)
	r := w.console("POST", "/api/console/buy/keys/try", map[string]any{"key": secret, "model": "m-try"}, ck, csrf)
	var out struct{ Data tryResp }
	_ = json.Unmarshal([]byte(r.Body), &out.Data)
	if r.Status != 200 || !out.Data.OK || out.Data.RequestID == "" || out.Data.OutputTokens == 0 {
		t.Fatalf("try ok: %d %s", r.Status, r.Body)
	}
	if fr := w.fe.last(); fr.Model != "m-try" || !strings.Contains(string(fr.Body["max_tokens"]), "8") {
		t.Fatalf("forwarded %s %s", fr.Model, fr.Body["max_tokens"])
	}
	if ms := w.meters(out.Data.RequestID); len(ms) != 1 || num(ms[0]["user_id"]) != uid {
		t.Fatalf("meter for try: %+v", ms)
	}
	// 余额不足：返回错误码、改法和 help
	w.wallet(uid, 0, 0)
	r = w.console("POST", "/api/console/buy/keys/try", map[string]any{"key": secret, "model": "m-try"}, ck, csrf)
	out.Data = tryResp{}
	_ = json.Unmarshal([]byte(r.Body), &out.Data)
	if r.Status != 200 || out.Data.OK || out.Data.ErrorCode != "insufficient_balance" || out.Data.Help != "/wallet?action=recharge" || out.Data.Fix == "" {
		t.Fatalf("try fail: %s", r.Body)
	}
	// 别人的 Key：404
	other, otherSecret, _ := w.buyerKey(rich, keySpec{})
	_ = other
	if r := w.console("POST", "/api/console/buy/keys/try", map[string]any{"key": otherSecret, "model": "m-try"}, ck, csrf); r.Status != 404 {
		t.Fatalf("other key: %d %s", r.Status, r.Body)
	}
	// 每小时上限（测试开头设为 2：上面两次已用完）
	if r := w.console("POST", "/api/console/buy/keys/try", map[string]any{"key": secret, "model": "m-try"}, ck, csrf); r.Status != 429 {
		t.Fatalf("limit: %d %s", r.Status, r.Body)
	}
}

// 按 Key ID 代为试调——不带明文也能测；只能测自己的 Key；停用的 Key 返回网关的错误码；外部请求不能借此绕过鉴权。
func TestTryKeyByID(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-try", "ok")
	uid, _, kid := w.buyerKey(rich, keySpec{})
	ck, csrf := w.session(uid)
	path := "/api/console/buy/keys/" + ids.Format(ids.APIKey, kid) + "/try"
	r := w.console("POST", path, map[string]any{"model": "m-try"}, ck, csrf)
	var out tryResp
	_ = json.Unmarshal([]byte(r.Body), &out)
	if r.Status != 200 || !out.OK || out.RequestID == "" || out.OutputTokens == 0 {
		t.Fatalf("try by id: %d %s", r.Status, r.Body)
	}
	if ms := w.meters(out.RequestID); len(ms) != 1 || num(ms[0]["user_id"]) != uid || num(ms[0]["api_key_id"]) != kid {
		t.Fatalf("meter for try by id: %+v", ms)
	}
	// 别人的 Key、乱写的 ID：404
	_, _, otherKid := w.buyerKey(rich, keySpec{})
	if r := w.console("POST", "/api/console/buy/keys/"+ids.Format(ids.APIKey, otherKid)+"/try", map[string]any{"model": "m-try"}, ck, csrf); r.Status != 404 {
		t.Fatalf("other key: %d %s", r.Status, r.Body)
	}
	if r := w.console("POST", "/api/console/buy/keys/nope/try", map[string]any{"model": "m-try"}, ck, csrf); r.Status != 404 {
		t.Fatalf("bad id: %d %s", r.Status, r.Body)
	}
	// 停用的 Key：照常走网关鉴权，返回 Key 停用的错误
	w.exec(`UPDATE api_keys SET status = $2 WHERE id = $1`, kid, enum.KeyDisabled)
	r = w.console("POST", path, map[string]any{"model": "m-try"}, ck, csrf)
	out = tryResp{}
	_ = json.Unmarshal([]byte(r.Body), &out)
	if r.Status != 200 || out.OK || out.ErrorCode == "" {
		t.Fatalf("disabled key try: %s", r.Body)
	}
	// 外部 /v1 请求不带 Key：仍然 401（受信哈希只能在进程内放入）
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-try", nil), nil); r.Status != 401 {
		t.Fatalf("no key on /v1: %d %s", r.Status, r.Body)
	}
}

// 审查修复：试调是平台发出的，不能把买家浏览器的 IP 当调用 IP——
// 不限 IP 的 Key 试调后不采集调用 IP 信号；设了 IP 白名单的 Key 直接说明「不支持在线测试」，不发请求、不写拒绝日志。
func TestTryKeyIgnoresBrowserIP(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-try", "ok")
	uid, secret, kid := w.buyerKey(rich, keySpec{})
	ck, csrf := w.session(uid)
	r := w.console("POST", "/api/console/buy/keys/try", map[string]any{"key": secret, "model": "m-try"}, ck, csrf)
	var out tryResp
	_ = json.Unmarshal([]byte(r.Body), &out)
	if r.Status != 200 || !out.OK {
		t.Fatalf("try ok: %d %s", r.Status, r.Body)
	}
	time.Sleep(300 * time.Millisecond)
	var sig int
	_ = w.pool.QueryRow(w.ctx, `SELECT count(*) FROM identity_signals WHERE user_id = $1 AND kind = $2`, uid, enum.SignalCallIP).Scan(&sig)
	if sig != 0 {
		t.Fatalf("browser ip recorded as call ip: %d", sig)
	}
	w.setAllowlist(kid, "1.2.3.4")
	r = w.console("POST", "/api/console/buy/keys/try", map[string]any{"key": secret, "model": "m-try"}, ck, csrf)
	out = tryResp{}
	_ = json.Unmarshal([]byte(r.Body), &out)
	if r.Status != 200 || out.OK || out.ErrorCode != "ip_not_allowed" || !strings.Contains(out.Message, "不支持在线测试") ||
		!strings.Contains(out.Fix, "白名单内的服务器") || out.RequestID != "" {
		t.Fatalf("allowlist try: %s", r.Body)
	}
	time.Sleep(300 * time.Millisecond)
	var rej int
	_ = w.pool.QueryRow(w.ctx, `SELECT count(*) FROM gateway_rejections WHERE user_id = $1`, uid).Scan(&rej)
	if rej != 0 {
		t.Fatalf("try must not write rejection: %d", rej)
	}
}
