package risk

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/batch"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/risk/riskcore"
	"speedtoken/server/internal/settlement/settletest"
)

func listEventsAs(t *testing.T, r *Service, q string) []EventDTO {
	t.Helper()
	req := httptest.NewRequest("GET", "/api/admin/risk-events?"+q, nil).
		WithContext(auth.WithStaff(context.Background(), &auth.Session{SubjectID: 1, Role: enum.RoleSuper}))
	rr := httptest.NewRecorder()
	httpx.Handle(r.handleAdminEvents).ServeHTTP(rr, req)
	var out struct {
		Items []EventDTO `json:"items"`
	}
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &out) != nil {
		t.Fatalf("%s %d %s", q, rr.Code, rr.Body)
	}
	return out.Items
}

// 默认页签「系统已处置、需你复核」只列暂停 / 拦截的待复核，告警类单独页签；按处置严重程度排序；对象可一键操作的给出操作码。
func TestRiskEventViewsAndSeverity(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	now := k.Clk.Now()
	u := k.User(0, "", true)
	key := testfx.APIKey(t, k.DB, u, "生产", 1, nil, nil)
	pl := evt(k, "low_success", int64(enum.SubjectListing), 11, enum.RiskPauseListing, now.Add(-3*time.Hour), `{}`)
	ps := evt(k, "related_party", int64(enum.SubjectUser), u, enum.RiskPauseSettlement, now.Add(-time.Hour), `{}`)
	al := evt(k, RuleKeySpikeCode, int64(enum.SubjectKey), key, enum.RiskAlert, now.Add(-2*time.Hour), `{}`)
	rec := evt(k, riskcore.RuleWashTrade, int64(enum.SubjectUser), u, enum.RiskRecordOnly, now.Add(-4*time.Hour), `{}`)
	done := evt(k, "low_success", int64(enum.SubjectListing), 12, enum.RiskPauseListing, now, `{}`)
	k.Exec(`UPDATE risk_events SET status = 2 WHERE id = $1`, done)

	rv := listEventsAs(t, r, "view=review&sort=severity")
	if len(rv) != 2 || rv[0].ID != ids.Format(ids.RiskEvent, ps) || rv[1].ID != ids.Format(ids.RiskEvent, pl) {
		t.Fatalf("review view %+v", rv)
	}
	if strings.Join(rv[1].QuickOps, ",") != OpDelist+","+OpUnpause || len(rv[0].QuickOps) != 0 {
		t.Fatalf("quick ops %v %v", rv[0].QuickOps, rv[1].QuickOps)
	}
	alv := listEventsAs(t, r, "view=alert&sort=severity")
	if len(alv) != 2 || alv[0].ID != ids.Format(ids.RiskEvent, al) || alv[1].ID != ids.Format(ids.RiskEvent, rec) {
		t.Fatalf("alert view %+v", alv)
	}
	if strings.Join(alv[0].QuickOps, ",") != OpDisableKey {
		t.Fatalf("key ops %v", alv[0].QuickOps)
	}
	if all := listEventsAs(t, r, "view=all"); len(all) != 5 {
		t.Fatalf("all %d", len(all))
	}
	if code, _ := adminCall(r, r.handleAdminEvents, "GET", "", 1, enum.RoleSuper, nil); code != 200 {
		t.Fatal(code)
	}
}

// 处理弹窗的一键操作与结论同一事务：停用 Key（发站内信、审计记员工）、维持暂停并下架；操作做不了时整笔回滚、结论不登记。
func TestRiskEventQuickOps(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	now := k.Clk.Now()
	k.Exec(`INSERT INTO staff (id, username, password_hash, role, display_name) VALUES (5, 'op5', 'x', 1, '运营乙')`)
	u := k.User(0, "", true)
	key := testfx.APIKey(t, k.DB, u, "生产", 1, nil, nil)
	ks := evt(k, RuleKeySpikeCode, int64(enum.SubjectKey), key, enum.RiskAlert, now.Add(-time.Hour), `{}`)

	// Key 事件不能做挂牌操作
	if _, _, err := r.ReviewEventOp(k.Ctx, 5, ks, "confirmed", "核实", OpDelist); httpx.AsError(err).Code != httpx.CodeInvalidRequest {
		t.Fatalf("bad op %v", err)
	}
	ev, model, err := r.ReviewEventOp(k.Ctx, 5, ks, "confirmed", "买家确认不是本人调用", OpDisableKey)
	if err != nil || model != "" || ev.Status != enum.RiskStatus(enum.RiskConfirmed) || len(ev.QuickOps) != 0 {
		t.Fatalf("disable key %+v %v", ev, err)
	}
	if st := k.Int64(`SELECT status FROM api_keys WHERE id = $1`, key); st != int64(enum.KeyDisabled) {
		t.Fatalf("key status %d", st)
	}
	if n := k.Int64(`SELECT count(*) FROM messages WHERE user_id = $1 AND title = 'API Key 已被平台停用'`, u); n != 1 {
		t.Fatalf("notice %d", n)
	}
	if n := k.Int64(`SELECT count(*) FROM audit_logs WHERE action = 'api_key.admin_disable' AND object_id = $1`, ids.Format(ids.APIKey, key)); n != 1 {
		t.Fatalf("key audit %d", n)
	}
	if n := k.Int64(`SELECT count(*) FROM audit_logs WHERE action = 'risk_event.review' AND after->>'op' = 'disable_key'`); n != 1 {
		t.Fatalf("review audit %d", n)
	}

	// 挂牌：系统暂停（计量）的维持暂停并下架
	testfx.Model(t, k.DB, "m-op", "v", 1, 1, 1)
	aid := testfx.Asset(t, k.DB, u, "资产", "relay-op.example.com", false)
	lid, _ := testfx.Listing(t, k.DB, aid, testfx.ListingOpt{Model: "m-op", PriceIn: 1_000_000, PriceOut: 2_000_000,
		Status: enum.ListingPaused, PauseReason: enum.PauseMetering, PausedBy: enum.PausedBySystem})
	mm := evt(k, riskcore.RuleMeteringMismatch, int64(enum.SubjectListing), lid, enum.RiskPauseListing, now.Add(-time.Hour), `{}`)
	// 卖家自己暂停的挂牌不能由运营解除：整笔回滚，事件仍待复核
	aid2 := testfx.Asset(t, k.DB, u, "资产二", "relay-op2.example.com", false)
	lid2, _ := testfx.Listing(t, k.DB, aid2, testfx.ListingOpt{Model: "m-op", PriceIn: 1_000_000, PriceOut: 2_000_000,
		Status: enum.ListingPaused, PauseReason: enum.PauseSeller, PausedBy: enum.PausedBySeller})
	sp := evt(k, riskcore.RuleMeteringMismatch, int64(enum.SubjectListing), lid2, enum.RiskPauseListing, now.Add(-time.Hour), `{}`)
	if _, _, err := r.ReviewEventOp(k.Ctx, 5, sp, "dismissed", "误报", OpUnpause); httpx.AsError(err).Code != httpx.CodeConflict {
		t.Fatalf("seller pause unpause %v", err)
	}
	if st, _, _ := evStatus(k, sp); st != enum.RiskPending {
		t.Fatalf("rolled back event status %d", st)
	}
	ev, model, err = r.ReviewEventOp(k.Ctx, 5, mm, "confirmed", "上游确实高报", OpDelist)
	if err != nil || model != "m-op" || ev.Status != enum.RiskStatus(enum.RiskConfirmed) {
		t.Fatalf("delist %+v %q %v", ev, model, err)
	}
	if st := k.Int64(`SELECT status FROM listings WHERE id = $1`, lid); st != int64(enum.ListingDelisted) {
		t.Fatalf("listing status %d", st)
	}
	// 已处理的不能再操作
	if _, _, err := r.ReviewEventOp(k.Ctx, 5, mm, "confirmed", "再来", OpDelist); httpx.AsError(err).Code != httpx.CodeConflict {
		t.Fatalf("again %v", err)
	}
}

// 疑似关联批量驳回只驳回两者之间没有成交的；有成交的这一条失败，要逐条确认。
func TestSuspectBatchDismiss(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	a := k.User(0, "", true)
	b := k.User(0, "", true)
	c := k.User(0, "", false)
	pair := func(x, y int64) int64 {
		if x > y {
			x, y = y, x
		}
		id := ids.New()
		k.Exec(`INSERT INTO account_suspects (id, user_a, user_b, score, status) VALUES ($1, $2, $3, 60, 1)`, id, x, y)
		return id
	}
	st := insertStaff(k, enum.RoleOperator)
	noTrade := pair(a, c)
	traded := pair(b, c)
	k.Deal(b, c, 1_000_000, k.Clk.Now().Add(-time.Hour))
	body := `{"ids":["` + ids.Format(ids.AccountSuspect, noTrade) + `","` + ids.Format(ids.AccountSuspect, traded) + `"],"note":"同一网吧的公共 IP"}`
	code, out := adminCall(r, r.handleSuspectBatchDismiss, "POST", body, st, enum.RoleOperator, nil)
	var res batch.Result
	if code != 200 || json.Unmarshal([]byte(out), &res) != nil || res.OK != 1 || res.Failed != 1 || res.Items[1].Code != string(httpx.CodeConflict) {
		t.Fatalf("%d %s", code, out)
	}
	if st := k.Int64(`SELECT status FROM account_suspects WHERE id = $1`, noTrade); st != 3 {
		t.Fatalf("no trade %d", st)
	}
	if st := k.Int64(`SELECT status FROM account_suspects WHERE id = $1`, traded); st != 1 {
		t.Fatalf("traded %d", st)
	}
	if code, _ := adminCall(r, r.handleSuspectBatchDismiss, "POST", `{"ids":["x"],"note":"短"}`, st, enum.RoleOperator, nil); code != 400 {
		t.Fatalf("short note %d", code)
	}
}

func TestStreamReviewQueues(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	now := k.Clk.Now()
	watch := evt(k, riskcore.RuleStreamDelivery, int64(enum.SubjectListing), 11, enum.RiskAlert, now, `{"recheck":{"phase":"insufficient"}}`)
	manual := evt(k, riskcore.RuleStreamDelivery, int64(enum.SubjectListing), 12, enum.RiskAlert, now, `{"recheck":{"phase":"persistent","escalated_at":"2026-12-16T04:00:00Z"}}`)
	for q, want := range map[string]int64{"view=review": manual, "human=true": manual, "view=alert": watch} {
		rows := listEventsAs(t, r, q)
		if len(rows) != 1 || rows[0].ID != ids.Format(ids.RiskEvent, want) {
			t.Fatalf("%s: %+v", q, rows)
		}
	}
	k.Exec(`UPDATE risk_events SET status=$2 WHERE id=$1`, manual, enum.RiskConfirmed)
	if rows := listEventsAs(t, r, "view=review"); len(rows) != 0 {
		t.Fatal("reviewed event still pending")
	}
}
