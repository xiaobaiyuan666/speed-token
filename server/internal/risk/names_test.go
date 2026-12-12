package risk

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/risk/riskcore"
	"speedtoken/server/internal/settlement/settletest"
)

// 风控事件的对象名称与所属用户、关联线索双方名称、发起人 / 复核人显示名；卖家侧不带后台账号名。
func TestEventAndLinkNames(t *testing.T) {
	kit := settletest.New(t)
	r := New(kit.S, nil)
	seller := kit.User(enum.KYCEnterprise, "S", true)
	buyer := kit.User(enum.KYCIndividual, "B", false)
	kit.Exec(`INSERT INTO staff (id, username, password_hash, role, display_name) VALUES (41, 'fin41', 'x', 2, '财务甲'), (42, 'sup42', 'x', 3, NULL), (5, 'op5', 'x', 1, '运营乙')`)
	evID, _, err := riskcore.RecordEvent(kit.Ctx, kit.DB, riskcore.Event{RuleCode: riskcore.RuleConcentration, SubjectType: enum.SubjectUser,
		SubjectID: seller, Action: enum.RiskAlert, Evidence: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := riskcore.RecordEvent(kit.Ctx, kit.DB, riskcore.Event{RuleCode: "metering_mismatch", SubjectType: enum.SubjectListing,
		SubjectID: ids.New(), Action: enum.RiskRecordOnly, Evidence: map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReviewEvent(kit.Ctx, 5, evID, "confirmed", "已核实"); err != nil {
		t.Fatal(err)
	}
	get := func(h func(http.ResponseWriter, *http.Request) error, path string, ctx context.Context) []map[string]any {
		req := httptest.NewRequest("GET", path, nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		httpx.Handle(h).ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%s %d %s", path, rec.Code, rec.Body)
		}
		var out struct {
			Items []map[string]any `json:"items"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.Items
	}
	staffCtx := auth.WithStaff(context.Background(), &auth.Session{SubjectID: 42, Role: enum.RoleSuper})
	byRule := map[string]map[string]any{}
	for _, it := range get(r.handleAdminEvents, "/api/admin/risk-events", staffCtx) {
		byRule[it["rule_code"].(string)] = it
	}
	ev := byRule[riskcore.RuleConcentration]
	if ev == nil || ev["subject_user_id"] != ids.Format(ids.User, seller) || ev["subject_user_name"] != "主体"+ids.Encode(seller) ||
		!strings.Contains(ev["subject_label"].(string), "****") || ev["reviewer_name"] != "运营乙" {
		t.Fatalf("user event %v", ev)
	}
	if gone := byRule["metering_mismatch"]; gone == nil || gone["subject_label"] != nil || gone["subject_user_id"] != nil {
		t.Fatalf("missing object must be null %v", gone)
	}
	// 抽屉链接直达：?id= 只取这一条
	if one := get(r.handleAdminEvents, "/api/admin/risk-events?id="+ids.Format(ids.RiskEvent, evID), staffCtx); len(one) != 1 || one[0]["id"] != ids.Format(ids.RiskEvent, evID) {
		t.Fatalf("by id %v", one)
	}
	// ?user_id= 按事件对象所属用户筛（用户详情「相关记录」）
	if mine := get(r.handleAdminEvents, "/api/admin/risk-events?user_id="+ids.Format(ids.User, seller), staffCtx); len(mine) != 1 || mine[0]["id"] != ids.Format(ids.RiskEvent, evID) {
		t.Fatalf("by user %v", mine)
	}
	if none := get(r.handleAdminEvents, "/api/admin/risk-events?user_id="+ids.Format(ids.User, buyer), staffCtx); len(none) != 0 {
		t.Fatalf("other user %v", none)
	}
	sellerCtx := auth.WithUser(context.Background(), &auth.Session{SubjectID: seller})
	for _, it := range get(r.handleSellerEvents, "/api/console/sell/risk-events", sellerCtx) {
		if it["reviewer_name"] != nil || it["subject_user_name"] != nil {
			t.Fatalf("seller view leaks staff / user names %v", it)
		}
	}

	if _, err := riskcore.UpsertLink(kit.Ctx, kit.DB, buyer, seller, riskcore.Match{Signal: enum.RelPayoutAcct, Detail: "同一收款账户"}); err != nil {
		t.Fatal(err)
	}
	var linkID int64
	if err := kit.DB.QueryRow(kit.Ctx, `SELECT id FROM related_party_links WHERE buyer_id = $1 AND seller_id = $2`, buyer, seller).Scan(&linkID); err != nil {
		t.Fatal(err)
	}
	kit.Exec(`UPDATE system_settings SET value = 'true' WHERE key = 'approval_single_admin'`)
	if _, err := r.RequestLinkAction(kit.Ctx, fin, linkID, linkDismiss, "不是关联"); err != nil {
		t.Fatal(err)
	}
	// 单管理员模式下发起即生效，复核人记为发起人
	links := get(r.handleLinks, "/api/admin/related-parties", auth.WithStaff(context.Background(), &auth.Session{SubjectID: 41, Role: enum.RoleFinance}))
	if len(links) != 1 {
		t.Fatalf("links %v", links)
	}
	l := links[0]
	if l["seller_name"] != "主体"+ids.Encode(seller) || !strings.HasPrefix(l["buyer_name"].(string), "主") || !strings.Contains(l["buyer_name"].(string), "*") ||
		l["applicant_name"] != "财务甲" || l["reviewer_name"] != "财务甲" {
		t.Fatalf("link names %v", l)
	}
}
