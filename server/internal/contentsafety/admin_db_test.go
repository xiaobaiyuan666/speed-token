package contentsafety

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/moderation"
	"speedtoken/server/internal/platform/moderation/keyword"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/risk/riskcore"
)

type fx struct {
	t    *testing.T
	ctx  context.Context
	d    *app.Deps
	clk  *clock.Fake
	h    *handler
	mux  *http.ServeMux
	opA  int64 // 运营甲
	opB  int64 // 运营乙
	user int64
	key  int64
}

func newFx(t *testing.T) *fx {
	t.Helper()
	pool := dbtest.New(t)
	enc, api, _ := testCrypto(t)
	clk := clock.NewFake(time.Date(2026, 11, 21, 2, 0, 0, 0, time.UTC))
	d := &app.Deps{Process: app.ProcAPI, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Clock: clk, DB: pool,
		Settings: settings.New(pool), Encrypter: enc, Opener: api, Keyword: keyword.NewLoader(pool, nil)}
	f := &fx{t: t, ctx: context.Background(), d: d, clk: clk}
	f.h = newHandler(d)
	f.mux = http.NewServeMux()
	// 与 Register 同一组路由，去掉会话中间件（测试直接把后台会话放进 context）
	for p, fn := range map[string]func(http.ResponseWriter, *http.Request) error{
		"GET /api/admin/content-hits": f.h.list, "GET /api/admin/content-hits/view-requests": f.h.listViews,
		"POST /api/admin/content-hits/view-requests/{id}/review": f.h.reviewView, "GET /api/admin/content-hits/{id}": f.h.detail,
		"POST /api/admin/content-hits/{id}/view-requests": f.h.createView, "POST /api/admin/content-hits/{id}/reveal": f.h.reveal,
		"POST /api/admin/content-hits/{id}/review": f.h.review, "POST /api/admin/content-hits/{id}/hold": f.h.hold,
		"POST /api/admin/content-hits/{id}/unlock-key": f.h.unlockKey,
		"GET /api/admin/content-safety/guard":          f.h.getGuard, "PUT /api/admin/content-safety/guard": f.h.putGuard,
		"GET /api/admin/content-safety/words": f.h.listWords, "POST /api/admin/content-safety/words": f.h.addWord,
		"POST /api/admin/content-safety/words/import": f.h.importWords, "PATCH /api/admin/content-safety/words/{id}": f.h.patchWord,
	} {
		f.mux.Handle(p, httpx.Handle(fn))
	}
	f.opA, f.opB = f.staff("运营甲"), f.staff("运营乙")
	f.user = testfx.User(t, pool)
	f.key = testfx.APIKey(t, pool, f.user, "生产", enum.KeyEnabled, nil, nil)
	return f
}

func (f *fx) staff(name string) int64 {
	id := ids.New()
	f.exec(`INSERT INTO staff (id, username, password_hash, role, display_name) VALUES ($1, $2, 'x', 1, $3)`, id, "op"+ids.Encode(id), name)
	return id
}

func (f *fx) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.d.DB.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fx) int(sql string, args ...any) int64 {
	f.t.Helper()
	var n int64
	if err := f.d.DB.QueryRow(f.ctx, sql, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// call 以员工 staff 的身份调接口，返回状态码与响应体。
func (f *fx) call(staff int64, method, path string, body any) (int, []byte, http.Header) {
	f.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd).WithContext(auth.WithStaff(f.ctx, &auth.Session{Realm: "staff", SubjectID: staff, Role: enum.RoleOperator}))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rr := httptest.NewRecorder()
	f.mux.ServeHTTP(rr, req)
	return rr.Code, rr.Body.Bytes(), rr.Header()
}

func (f *fx) ok(staff int64, method, path string, body, out any) {
	f.t.Helper()
	code, b, _ := f.call(staff, method, path, body)
	if code != 200 {
		f.t.Fatalf("%s %s → %d %s", method, path, code, b)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			f.t.Fatal(err)
		}
	}
}

// hit 写一条带密文正文的命中（不经升级）。
func (f *fx) hit(at time.Time, req string) int64 {
	f.t.Helper()
	h := &Hit{ID: ids.New(), RequestID: req, UserID: f.user, APIKeyID: f.key, ModelCode: "glm-4", CallType: enum.CallChat,
		Direction: DirectionInput, Stage: StageInput, Action: ActionRejected, CreatedAt: at}
	h.FromVerdict(keyword.Name, keyword.VerdictOf([]keyword.Hit{{Word: "x", Category: keyword.CatContraband}}))
	var err error
	h.BodyEnc, h.BodyChars, h.BodyTruncated, err = SealBody(f.ctx, f.d.Encrypter, h.ID, Body{Input: "前文 " + moderation.MarkerHit, Output: "答 " + moderation.MarkerHit}, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := Insert(f.ctx, f.d.DB, h, at); err != nil {
		f.t.Fatal(err)
	}
	return h.ID
}

func (f *fx) noPlaintextInAudit() {
	f.t.Helper()
	if n := f.int(`SELECT count(*) FROM audit_logs a WHERE a::text LIKE '%' || $1 || '%'`, moderation.MarkerHit); n != 0 {
		f.t.Fatalf("audit_logs 里有明文 %d", n)
	}
}

func errCode(b []byte) string {
	var e struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(b, &e)
	return e.Error.Code + ":" + e.Error.Message
}

// 两人审批查看正文——自批 403、非申请人 403、看一次、过期与清除后拒绝；审计不含明文。
func TestViewTwoPersonDB(t *testing.T) {
	f := newFx(t)
	now := f.clk.Now()
	id := f.hit(now.Add(-time.Hour), "req-view")
	hp := "/api/admin/content-hits/" + ids.Format(ids.ContentHit, id)

	// 列表、详情只有元数据
	var list httpx.List[HitItem]
	f.ok(f.opA, "GET", "/api/admin/content-hits?status=pending&q=req-view", nil, &list)
	if list.Total != 1 || list.Items[0].Labels[0] != keyword.CatContraband || !list.Items[0].BodyAvailable || list.Items[0].Action != "rejected" {
		t.Fatalf("list %+v", list)
	}
	f.ok(f.opA, "GET", "/api/admin/content-hits?q="+ids.Format(ids.User, f.user), nil, &list)
	if list.Total != 1 {
		t.Fatal(list.Total)
	}
	code, b, _ := f.call(f.opA, "GET", hp, nil)
	if code != 200 || bytes.Contains(b, []byte(moderation.MarkerHit)) {
		t.Fatalf("detail %d %s", code, b)
	}
	var det HitDetail
	_ = json.Unmarshal(b, &det)
	if det.UserHits24h != 1 || det.APIKeyStatus != "enabled" || det.Provider != "keyword" || det.CallType != "chat" {
		t.Fatalf("detail %+v", det)
	}

	var v ViewRequest
	if code, _, _ := f.call(f.opA, "POST", hp+"/view-requests", ViewRequestBody{Reason: ""}); code != 400 {
		t.Fatal("理由必填")
	}
	f.ok(f.opA, "POST", hp+"/view-requests", ViewRequestBody{Reason: "协查核实"}, &v)
	if v.Status != "pending" || v.CanReview || v.CanReveal {
		t.Fatalf("%+v", v)
	}
	if code, _, _ := f.call(f.opA, "POST", hp+"/view-requests", ViewRequestBody{Reason: "再来一张"}); code != 409 {
		t.Fatal("同一人同一记录只能一张待审批")
	}
	var pend httpx.List[ViewRequest]
	f.ok(f.opB, "GET", "/api/admin/content-hits/view-requests?status=pending&reviewable=1", nil, &pend)
	if pend.Total != 1 || !pend.Items[0].CanReview {
		t.Fatalf("pending %+v", pend)
	}
	// 「查看申请」页签不含自己发起的
	f.ok(f.opA, "GET", "/api/admin/content-hits/view-requests?status=pending&reviewable=1", nil, &pend)
	if pend.Total != 0 || len(pend.Items) != 0 {
		t.Fatalf("own pending %+v", pend)
	}
	rp := "/api/admin/content-hits/view-requests/" + v.ID + "/review"
	// 未批准不能看
	if code, _, _ := f.call(f.opA, "POST", hp+"/reveal", RevealBody{ViewRequestID: v.ID}); code != 409 {
		t.Fatal("未批准")
	}
	if code, b, _ := f.call(f.opA, "POST", rp, ViewReviewBody{Decision: "approve"}); code != 403 {
		t.Fatalf("自批应 403: %d %s", code, b)
	}
	f.ok(f.opB, "POST", rp, ViewReviewBody{Decision: "approve"}, &v)
	if v.Status != "approved" || v.ExpiresAt == nil || !v.ExpiresAt.Equal(now.Add(30*time.Minute)) {
		t.Fatalf("%+v", v)
	}
	if code, _, _ := f.call(f.opB, "POST", rp, ViewReviewBody{Decision: "reject", Note: "x"}); code != 409 {
		t.Fatal("已审批的不能再审")
	}
	if code, _, _ := f.call(f.opB, "POST", hp+"/reveal", RevealBody{ViewRequestID: v.ID}); code != 403 {
		t.Fatal("审批人不能看，只有申请人")
	}
	code, b, hdr := f.call(f.opA, "POST", hp+"/reveal", RevealBody{ViewRequestID: v.ID})
	var rv RevealResponse
	if code != 200 || json.Unmarshal(b, &rv) != nil || !strings.Contains(rv.Input, moderation.MarkerHit) || !strings.Contains(rv.Output, moderation.MarkerHit) {
		t.Fatalf("reveal %d %s", code, b)
	}
	if hdr.Get("Cache-Control") != "no-store" {
		t.Fatal("reveal 必须 no-store")
	}
	if code, b, _ := f.call(f.opA, "POST", hp+"/reveal", RevealBody{ViewRequestID: v.ID}); code != 409 || !strings.Contains(errCode(b), "查看过") {
		t.Fatalf("只能看一次 %d %s", code, b)
	}
	if n := f.int(`SELECT count(*) FROM audit_logs WHERE action = 'kms.decrypt' AND object_type = 'content_hit' AND object_id = $1`, ids.Format(ids.ContentHit, id)); n != 1 {
		t.Fatalf("kms.decrypt 审计 %d", n)
	}
	if n := f.int(`SELECT count(*) FROM audit_logs WHERE action IN ('content_hit.view_request', 'content_hit.view_review', 'content_hit.view')`); n != 3 {
		t.Fatalf("审批审计 %d", n)
	}

	// 过期
	var v2 ViewRequest
	f.ok(f.opA, "POST", hp+"/view-requests", ViewRequestBody{Reason: "再次核实"}, &v2)
	f.ok(f.opB, "POST", "/api/admin/content-hits/view-requests/"+v2.ID+"/review", ViewReviewBody{Decision: "approve"}, nil)
	f.clk.Advance(31 * time.Minute)
	if code, b, _ := f.call(f.opA, "POST", hp+"/reveal", RevealBody{ViewRequestID: v2.ID}); code != 409 || !strings.Contains(errCode(b), "过期") {
		t.Fatalf("过期 %d %s", code, b)
	}
	// 驳回必须写意见；驳回后不能看
	var v3 ViewRequest
	f.ok(f.opA, "POST", hp+"/view-requests", ViewRequestBody{Reason: "第三次"}, &v3)
	if code, _, _ := f.call(f.opB, "POST", "/api/admin/content-hits/view-requests/"+v3.ID+"/review", ViewReviewBody{Decision: "reject"}); code != 400 {
		t.Fatal("驳回须写意见")
	}
	f.ok(f.opB, "POST", "/api/admin/content-hits/view-requests/"+v3.ID+"/review", ViewReviewBody{Decision: "reject", Note: "理由不足"}, nil)
	if code, _, _ := f.call(f.opA, "POST", hp+"/reveal", RevealBody{ViewRequestID: v3.ID}); code != 409 {
		t.Fatal("驳回的不能看")
	}
	// 已批准、未看，正文被清除后不能看，也不能再申请
	var v4 ViewRequest
	f.ok(f.opA, "POST", hp+"/view-requests", ViewRequestBody{Reason: "第四次"}, &v4)
	f.ok(f.opB, "POST", "/api/admin/content-hits/view-requests/"+v4.ID+"/review", ViewReviewBody{Decision: "approve"}, nil)
	if n, err := PurgeBodies(f.ctx, f.d.DB, f.clk.Now().AddDate(0, 7, 0)); err != nil || n != 1 {
		t.Fatalf("purge %d %v", n, err)
	}
	if code, b, _ := f.call(f.opA, "POST", hp+"/reveal", RevealBody{ViewRequestID: v4.ID}); code != 409 || !strings.Contains(errCode(b), "已清除") {
		t.Fatalf("已清除 %d %s", code, b)
	}
	if code, _, _ := f.call(f.opB, "POST", hp+"/view-requests", ViewRequestBody{Reason: "清除后"}); code != 409 {
		t.Fatal("清除后不能申请")
	}
	f.noPlaintextInAudit()
}

// 复核结论与快捷处置：只有确认违规能做快捷处置；停用 Key、冻结用户同一事务；已复核 409。
func TestReviewHitDB(t *testing.T) {
	f := newFx(t)
	now := f.clk.Now()
	a := f.hit(now.Add(-time.Hour), "req-a")
	b := f.hit(now.Add(-time.Minute), "req-b")
	ap, bp := "/api/admin/content-hits/"+ids.Format(ids.ContentHit, a), "/api/admin/content-hits/"+ids.Format(ids.ContentHit, b)
	if code, _, _ := f.call(f.opA, "POST", ap+"/review", ReviewBody{Status: "confirmed"}); code != 400 {
		t.Fatal("备注必填")
	}
	if code, _, _ := f.call(f.opA, "POST", ap+"/review", ReviewBody{Status: "false_positive", Note: "误判", Ops: []string{OpDisableKey}}); code != 400 {
		t.Fatal("误判不能快捷处置")
	}
	var d HitDetail
	f.ok(f.opA, "POST", ap+"/review", ReviewBody{Status: "false_positive", Note: "正常医学讨论"}, &d)
	if d.Status != "false_positive" || d.ReviewedBy != "运营甲" || d.Note != "正常医学讨论" {
		t.Fatalf("%+v", d)
	}
	if code, _, _ := f.call(f.opB, "POST", ap+"/review", ReviewBody{Status: "confirmed", Note: "改判"}); code != 409 {
		t.Fatal("已复核 409")
	}
	f.ok(f.opA, "POST", bp+"/review", ReviewBody{Status: "confirmed", Note: "确认违禁内容", Ops: []string{OpDisableKey, OpDisableUser}}, &d)
	if d.Status != "confirmed" || d.APIKeyStatus != "disabled" || !d.APIKeyPlatformLocked {
		t.Fatalf("%+v", d)
	}
	if st := f.int(`SELECT status FROM users WHERE id = $1`, f.user); st != int64(enum.UserDisabled) {
		t.Fatalf("user status %d", st)
	}
	if n := f.int(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = $2`, f.user, int16(notify.KindContentSafety)); n != 1 {
		t.Fatalf("Key 停用站内信 %d", n)
	}
	if n := f.int(`SELECT count(*) FROM messages WHERE user_id = $1 AND body LIKE '%确认违禁内容%'`, f.user); n != 0 {
		t.Fatal("站内信不能带复核备注")
	}
	if n := f.int(`SELECT count(*) FROM audit_logs WHERE action = 'content_hit.review'`); n != 2 {
		t.Fatalf("审计 %d", n)
	}
	// 解除平台停用：说明必填；解除后 Key 仍停用、锁去掉、发站内信；再解 409
	if code, _, _ := f.call(f.opB, "POST", bp+"/unlock-key", UnlockKeyBody{}); code != 400 {
		t.Fatal("说明必填")
	}
	f.ok(f.opB, "POST", bp+"/unlock-key", UnlockKeyBody{Note: "买家申诉，复核后解除"}, &d)
	if d.APIKeyPlatformLocked || d.APIKeyStatus != "disabled" {
		t.Fatalf("unlock %+v", d)
	}
	if code, _, _ := f.call(f.opB, "POST", bp+"/unlock-key", UnlockKeyBody{Note: "再来"}); code != 409 {
		t.Fatal("没加锁 409")
	}
	if n := f.int(`SELECT count(*) FROM audit_logs WHERE action = 'api_key.platform_unlock'`); n != 1 {
		t.Fatalf("解除审计 %d", n)
	}
	f.noPlaintextInAudit()
}

// 法律保全与两个清理任务：保全中不清正文、不删元数据；元数据清理不低于 190 天。
func TestHoldPurgeCleanupDB(t *testing.T) {
	f := newFx(t)
	now := f.clk.Now()
	old := f.hit(now.AddDate(0, 0, -200), "req-old")       // 正文到期、元数据过 190 天
	held := f.hit(now.AddDate(0, 0, -200), "req-held")     // 同上，但在保全中
	mid := f.hit(now.AddDate(0, 0, -100), "req-mid")       // 正文未到期（6 个月 ≈ 181 天）
	recent := f.hit(now.AddDate(0, 0, -185), "req-recent") // 正文到期（下面改 body_purge_at），元数据未过 190 天
	f.exec(`UPDATE content_hits SET created_at = $2 WHERE id = $1`, recent, now.AddDate(0, 0, -185))
	f.exec(`UPDATE content_hits SET body_purge_at = $2 WHERE id = $1`, recent, now.AddDate(0, 0, -1))
	hp := "/api/admin/content-hits/" + ids.Format(ids.ContentHit, held)

	if code, _, _ := f.call(f.opA, "POST", hp+"/hold", HoldBody{Reason: "公安协查 2026-001"}); code != 400 {
		t.Fatal("截止时间必填且晚于现在")
	}
	until := now.AddDate(1, 0, 0)
	var d HitDetail
	f.ok(f.opA, "POST", hp+"/hold", HoldBody{Until: &until, Reason: "公安协查 2026-001"}, &d)
	if !d.LegalHold || d.HoldReason != "公安协查 2026-001" || d.HoldBy != "运营甲" {
		t.Fatalf("%+v", d)
	}
	var list httpx.List[HitItem]
	f.ok(f.opA, "GET", "/api/admin/content-hits?hold=1", nil, &list)
	if list.Total != 1 || list.Items[0].ID != ids.Format(ids.ContentHit, held) {
		t.Fatalf("hold filter %+v", list)
	}

	n, err := PurgeBodies(f.ctx, f.d.DB, now)
	if err != nil || n != 2 {
		t.Fatalf("purge %d %v", n, err)
	}
	body := func(id int64) bool {
		return f.int(`SELECT count(*) FROM content_hits WHERE id = $1 AND body_enc IS NOT NULL`, id) == 1
	}
	if body(old) || body(recent) || !body(held) || !body(mid) {
		t.Fatal("正文清除范围不对")
	}
	if f.int(`SELECT count(*) FROM content_hits WHERE id = $1 AND body_purged_at IS NOT NULL`, old) != 1 {
		t.Fatal("body_purged_at")
	}
	// 设置 10 天也按 190 天下限
	if n, err := CleanupHits(f.ctx, f.d.DB, 10, now); err != nil || n != 1 {
		t.Fatalf("cleanup %d %v", n, err)
	}
	exists := func(id int64) bool { return f.int(`SELECT count(*) FROM content_hits WHERE id = $1`, id) == 1 }
	if exists(old) || !exists(held) || !exists(mid) || !exists(recent) {
		t.Fatal("元数据清理范围不对")
	}
	// 解除保全后照常清理
	d = HitDetail{}
	f.ok(f.opB, "POST", hp+"/hold", HoldBody{Release: true, Reason: "协查结束"}, &d)
	if d.LegalHold || d.LegalHoldUntil != nil {
		t.Fatalf("%+v", d)
	}
	if code, _, _ := f.call(f.opB, "POST", hp+"/hold", HoldBody{Release: true, Reason: "再解"}); code != 409 {
		t.Fatal("不在保全中")
	}
	if n, _ := PurgeBodies(f.ctx, f.d.DB, now); n != 1 {
		t.Fatal("解除后清正文")
	}
	if n, _ := CleanupHits(f.ctx, f.d.DB, 10, now); n != 1 || exists(held) || !exists(recent) {
		t.Fatal("解除后清元数据")
	}
	if n := f.int(`SELECT count(*) FROM audit_logs WHERE action IN ('content_hit.hold', 'content_hit.release')`); n != 2 {
		t.Fatalf("保全审计 %d", n)
	}
}

func (f *fx) record(st *Store, at time.Time, req string, keyID int64) *Hit {
	f.t.Helper()
	h := &Hit{RequestID: req, UserID: f.user, APIKeyID: keyID, ModelCode: "glm-4", CallType: enum.CallChat,
		Direction: DirectionInput, Stage: StageInput, Action: ActionRejected, CreatedAt: at}
	h.FromVerdict(keyword.Name, keyword.VerdictOf([]keyword.Hit{{Word: "x", Category: keyword.CatContraband}}))
	if err := st.Record(f.ctx, h); err != nil {
		f.t.Fatal(err)
	}
	return h
}

// 24 小时内第 3 次命中生成 L3 风控事件，同一用户同一天只一条；重复命中自动停 Key 是内置规则（没有开关）。
func TestEscalateDB(t *testing.T) {
	f := newFx(t)
	st := NewStore(f.d.DB, f.d.Settings)
	base := time.Date(2026, 11, 21, 2, 0, 0, 0, time.UTC) // 北京 10:00
	st.now = func() time.Time { return base.Add(time.Hour) }
	f.record(st, base, "r1", f.key)
	h2 := f.record(st, base.Add(time.Minute), "r2", f.key)
	if h2.RiskEventID != 0 || f.int(`SELECT count(*) FROM risk_events WHERE rule_code = $1`, riskcore.RuleContentSafety) != 0 {
		t.Fatal("2 次不升级")
	}
	// 同一请求的第二条命中不重复计次
	f.record(st, base.Add(2*time.Minute), "r2", f.key)
	if f.int(`SELECT count(*) FROM risk_events`) != 0 {
		t.Fatal("同一请求只算一次")
	}
	h3 := f.record(st, base.Add(3*time.Minute), "r3", f.key)
	if h3.RiskEventID == 0 {
		t.Fatal("第 3 次应升级")
	}
	var action, status, subj int16
	var ev string
	if err := f.d.DB.QueryRow(f.ctx, `SELECT action, status, subject_type, evidence::text FROM risk_events WHERE id = $1`, h3.RiskEventID).
		Scan(&action, &status, &subj, &ev); err != nil {
		t.Fatal(err)
	}
	// 第 3 次命中即停 Key，处置已做完，事件当场以「系统已停用 Key」关闭（已确认），不进待办
	if action != enum.RiskBlockKey || status != enum.RiskConfirmed || subj != enum.SubjectUser || !strings.Contains(ev, `"count": 3`) ||
		!strings.Contains(ev, ids.Format(ids.ContentHit, h3.ID)) {
		t.Fatalf("event %d %d %d %s", action, status, subj, ev)
	}
	if f.int(`SELECT status FROM api_keys WHERE id = $1`, f.key) != int64(enum.KeyDisabled) {
		t.Fatal("重复命中应停 Key")
	}
	if f.int(`SELECT count(*) FROM risk_events WHERE id = $1 AND evidence->>'key_disabled' = 'true' AND auto_rule = 'content_safety.disable_key'`, h3.RiskEventID) != 1 {
		t.Fatalf("停 Key 后事件证据记 key_disabled=true、自动关闭记规则：%s", ev)
	}
	if f.int(`SELECT count(*) FROM risk_events WHERE `+riskcore.OpsNeedsHumanSQL()) != 0 {
		t.Fatal("系统已停用 Key 的事件不进待办")
	}
	// 已停用的 Key 上在途请求又命中：挂到原事件，不另建
	h4 := f.record(st, base.Add(4*time.Minute), "r4", f.key)
	if h4.RiskEventID != h3.RiskEventID || f.int(`SELECT count(*) FROM risk_events`) != 1 {
		t.Fatal("停用后的命中挂到原事件")
	}
	if f.int(`SELECT risk_event_id FROM content_hits WHERE id = $1`, h4.ID) != h3.RiskEventID {
		t.Fatal("事件 ID 写回命中")
	}
	// 例外：停用后 7 天内同一用户在另一个 Key 上再次达到阈值——照样停这个 Key，但事件不关，留给人决定是否冻结账号
	other := testfx.APIKey(t, f.d.DB, f.user, "另一个", enum.KeyEnabled, nil, nil)
	h5 := f.record(st, base.Add(5*time.Minute), "r5", other)
	if h5.RiskEventID == 0 || h5.RiskEventID == h3.RiskEventID || f.int(`SELECT count(*) FROM risk_events`) != 2 {
		t.Fatalf("新 Key 再次达到阈值应新建事件：%d", h5.RiskEventID)
	}
	if f.int(`SELECT status FROM api_keys WHERE id = $1`, other) != int64(enum.KeyDisabled) {
		t.Fatal("新 Key 也停用")
	}
	if f.int(`SELECT count(*) FROM risk_events WHERE id = $1 AND status = 1 AND evidence->>'repeat_after_disable' = 'true'`, h5.RiskEventID) != 1 {
		t.Fatal("停用后再犯的事件留在待办")
	}
	if f.int(`SELECT count(*) FROM risk_events WHERE `+riskcore.OpsNeedsHumanSQL()) != 1 {
		t.Fatal("再犯计入待办")
	}
	// 第二天（北京时间）：还有待处理的事件 → 复用，不再新建（没有 Key 的命中）
	next := base.Add(16 * time.Hour) // 北京次日 02:00，24 小时窗口内
	st.now = func() time.Time { return next }
	if h6 := f.record(st, next, "r6", 0); h6.RiskEventID != h5.RiskEventID || f.int(`SELECT count(*) FROM risk_events`) != 2 {
		t.Fatal("有待处理事件时复用")
	}

	// 自动停 Key：新用户第 3 次命中停用该 Key、记系统自动动作、发站内信（带人工复核入口，不引用原文）
	f.user = testfx.User(t, f.d.DB)
	key2 := testfx.APIKey(t, f.d.DB, f.user, "测试", enum.KeyEnabled, nil, nil)
	for i := range 3 {
		f.record(st, next.Add(time.Duration(i)*time.Minute), fmt.Sprintf("u2-%d", i), key2)
	}
	if f.int(`SELECT status FROM api_keys WHERE id = $1`, key2) != int64(enum.KeyDisabled) {
		t.Fatal("重复命中应停 Key")
	}
	if f.int(`SELECT count(*) FROM api_keys WHERE id = $1 AND platform_locked_at IS NOT NULL`, key2) != 1 {
		t.Fatal("内容安全停的 Key 是平台停用，买家不能自行重新启用")
	}
	if f.int(`SELECT count(*) FROM risk_events WHERE subject_id = $1 AND evidence->>'key_disabled' = 'true'`, f.user) != 1 {
		t.Fatal("事件证据记 key_disabled=true")
	}
	if f.int(`SELECT count(*) FROM auto_actions WHERE rule = 'content_safety.disable_key' AND object_id = $1 AND user_id = $2`,
		ids.Format(ids.APIKey, key2), f.user) != 1 {
		t.Fatal("系统自动动作")
	}
	if f.int(`SELECT count(*) FROM audit_logs WHERE action = 'api_key.auto_disable' AND auto_rule = 'content_safety.disable_key'
		AND object_id = $1 AND auto_basis ? 'hit_count'`, ids.Format(ids.APIKey, key2)) != 1 {
		t.Fatal("审计记规则、版本与命中依据")
	}
	var target, body string
	if err := f.d.DB.QueryRow(f.ctx, `SELECT COALESCE(target, ''), body FROM messages WHERE user_id = $1 AND kind = $2`, f.user, int16(notify.KindContentSafety)).
		Scan(&target, &body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(target, "auto-reviews") || !strings.Contains(body, "人工复核") || strings.Contains(body, moderation.MarkerHit) {
		t.Fatalf("站内信 %s %s", target, body)
	}
	// 第 4 次：Key 已停用，不重复记动作与发信
	f.record(st, next.Add(5*time.Minute), "u2-3", key2)
	if f.int(`SELECT count(*) FROM auto_actions WHERE rule = 'content_safety.disable_key' AND object_id = $1`, ids.Format(ids.APIKey, key2)) != 1 {
		t.Fatal("幂等")
	}
}

// 护栏模式（未配置只能关闭、切换写审计、不需复核）与费用看板；词库增改、批量导入、搜索。
func TestGuardAndWordsDB(t *testing.T) {
	f := newFx(t)
	if rdb := testfx.Redis(t); rdb != nil {
		f.d.Redis = rdb
		_ = rdb.Del(f.ctx, moderation.GuardCallsKey(f.clk.Now())).Err()
		t.Cleanup(func() { _ = rdb.Del(context.Background(), moderation.GuardCallsKey(f.clk.Now())).Err() })
		for range 2000 {
			if err := moderation.CountGuardCall(f.ctx, rdb, f.clk.Now()); err != nil {
				t.Fatal(err)
			}
		}
	} else {
		t.Log("没有测试 Redis，跳过次数核对")
	}
	code, b, _ := f.call(f.opA, "PUT", "/api/admin/content-safety/guard", GuardBody{Mode: "sample"})
	if code != 400 || !strings.Contains(errCode(b), ErrGuardNotConfigured) {
		t.Fatalf("未配置 %d %s", code, b)
	}
	f.d.GuardConfigured = true
	pct := 20
	var g GuardView
	f.ok(f.opA, "PUT", "/api/admin/content-safety/guard", GuardBody{Mode: "sample", Percent: &pct}, &g)
	if g.Mode != "sample" || g.Percent != 20 || !g.Configured {
		t.Fatalf("%+v", g)
	}
	if f.d.Redis != nil && (g.TodayCalls != 2000 || g.MonthCalls != 2000 || g.EstCostToday != 3 || g.EstCostMonth != 3) {
		t.Fatalf("看板 %+v", g)
	}
	if cs := f.d.Settings.ContentSafety(f.ctx); cs.GuardMode != settings.GuardSample || cs.GuardSamplePercent != 20 {
		t.Fatalf("设置未生效 %+v", cs)
	}
	if n := f.int(`SELECT count(*) FROM audit_logs WHERE action = 'content_safety.guard_mode'`); n != 1 {
		t.Fatalf("审计 %d", n)
	}
	if n := f.int(`SELECT count(*) FROM setting_change_requests`); n != 0 {
		t.Fatal("护栏模式不需要两人复核")
	}
	bad := 101
	if code, _, _ := f.call(f.opA, "PUT", "/api/admin/content-safety/guard", GuardBody{Mode: "always", Percent: &bad}); code != 400 {
		t.Fatal("比例范围")
	}

	// 词库
	var w WordItem
	f.ok(f.opA, "POST", "/api/admin/content-safety/words", WordBody{Word: "Ｔｅｓｔ 违禁★词", Category: keyword.CatContraband}, &w)
	if w.Word != "test违禁词" || w.CategoryLabel == "" || !w.Enabled || w.CreatedBy != "运营甲" {
		t.Fatalf("%+v", w)
	}
	if code, b, _ := f.call(f.opA, "POST", "/api/admin/content-safety/words", WordBody{Word: "test 违禁词", Category: keyword.CatOther}); code != 409 ||
		!strings.Contains(errCode(b), "词库已有该词") {
		t.Fatalf("重复 %d %s", code, b)
	}
	if code, _, _ := f.call(f.opA, "POST", "/api/admin/content-safety/words", WordBody{Word: "★★", Category: keyword.CatOther}); code != 400 {
		t.Fatal("规范化后为空")
	}
	if hits := f.d.Keyword.Matcher(f.ctx).Match("这里有 TEST 违禁词"); len(hits) != 1 {
		t.Fatal("新增后本进程立即生效")
	}
	var res ImportResult
	f.ok(f.opA, "POST", "/api/admin/content-safety/words/import", ImportBody{
		Text: "# 注释\n甲词\n乙词,porn\n丙词\t涉政有害\n甲 词\ntest违禁词\n坏行,unknown\n", DefaultCategory: keyword.CatFraud}, &res)
	if res.Added != 3 || res.SkippedDuplicate != 2 || len(res.BadLines) != 1 || res.BadLines[0] != 7 {
		t.Fatalf("导入 %+v", res)
	}
	var list httpx.List[WordItem]
	f.ok(f.opA, "GET", "/api/admin/content-safety/words?q=乙", nil, &list)
	if list.Total != 1 || list.Items[0].Category != keyword.CatPorn {
		t.Fatalf("搜索 %+v", list)
	}
	off := false
	f.ok(f.opB, "PATCH", "/api/admin/content-safety/words/"+w.ID, WordPatch{Enabled: &off}, &w)
	if w.Enabled {
		t.Fatal("停用")
	}
	if hits := f.d.Keyword.Matcher(f.ctx).Match("test违禁词"); len(hits) != 0 {
		t.Fatal("停用后本进程立即不再命中")
	}
	f.ok(f.opA, "GET", "/api/admin/content-safety/words?enabled=false", nil, &list)
	if list.Total != 1 {
		t.Fatal(list.Total)
	}
	if n := f.int(`SELECT count(*) FROM audit_logs WHERE object_type = 'content_safety_word'`); n != 3 {
		t.Fatalf("词库审计 %d", n)
	}
	if code, _, _ := f.call(f.opA, "POST", "/api/admin/content-safety/words/import",
		ImportBody{Text: strings.Repeat("词\n", importMaxLines+1)}); code != 400 {
		t.Fatal("超过行数上限")
	}
}

// 升级失败不丢命中行（命中先单独提交），escalate_retry 补做；并发命中都能互相看到（计数截至现在，不按本条 created_at 截止）。
func TestEscalateFailureKeepsHitDB(t *testing.T) {
	f := newFx(t)
	st := NewStore(f.d.DB, f.d.Settings)
	base := time.Date(2026, 11, 21, 2, 0, 0, 0, time.UTC)
	st.now = func() time.Time { return base.Add(time.Minute) }
	f.record(st, base, "e1", f.key)
	f.record(st, base.Add(time.Second), "e2", f.key)
	f.exec(`ALTER TABLE risk_events ADD CONSTRAINT cs_test_block CHECK (rule_code <> 'content_safety') NOT VALID`) // 让升级写不进去
	h := &Hit{RequestID: "e3", UserID: f.user, APIKeyID: f.key, ModelCode: "glm-4", CallType: enum.CallChat,
		Direction: DirectionInput, Stage: StageInput, Action: ActionRejected, CreatedAt: base.Add(2 * time.Second)}
	h.FromVerdict(keyword.Name, keyword.VerdictOf([]keyword.Hit{{Word: "x", Category: keyword.CatContraband}}))
	if err := st.Record(f.ctx, h); !errors.Is(err, ErrEscalation) {
		t.Fatalf("应返回 ErrEscalation：%v", err)
	}
	if f.int(`SELECT count(*) FROM content_hits WHERE id = $1 AND risk_event_id IS NULL`, h.ID) != 1 {
		t.Fatal("升级失败时命中行要留下")
	}
	f.exec(`ALTER TABLE risk_events DROP CONSTRAINT cs_test_block`)
	if n, err := st.RetryEscalations(f.ctx); err != nil || n != 1 {
		t.Fatalf("retry %d %v", n, err)
	}
	if f.int(`SELECT count(*) FROM content_hits WHERE id = $1 AND risk_event_id IS NOT NULL`, h.ID) != 1 {
		t.Fatal("补做后挂上风控事件")
	}
	if n, _ := st.RetryEscalations(f.ctx); n != 0 {
		t.Fatalf("已挂事件的不再重做 %d", n)
	}
}
