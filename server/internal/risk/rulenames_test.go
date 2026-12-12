package risk

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/risk/riskcore"
	"speedtoken/server/internal/settlement/settletest"
)

// 合并后的风控告警通知跳到 /admin/risk?tab=events&rule_code=<代码>&human=false&status=pending，
// 风控事件页据此请求 view=all&status=pending&rule_code=<代码>（不带 human）：要能列出这些告警事件。
func TestAlertNoticeLinkListsEvents(t *testing.T) {
	kit := settletest.New(t)
	r := New(kit.S, nil)
	for i := 0; i < 2; i++ {
		if _, _, err := riskcore.RecordEvent(kit.Ctx, kit.DB, riskcore.Event{RuleCode: "verification_failed_listed", SubjectType: enum.SubjectListing,
			SubjectID: ids.New(), Action: enum.RiskAlert, Evidence: map[string]any{}}); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest("GET", "/api/admin/risk-events?view=all&status=pending&rule_code=verification_failed_listed", nil).
		WithContext(auth.WithStaff(context.Background(), &auth.Session{SubjectID: 42, Role: enum.RoleSuper}))
	rec := httptest.NewRecorder()
	httpx.Handle(r.handleAdminEvents).ServeHTTP(rec, req)
	var out struct {
		Items []map[string]any `json:"items"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil || len(out.Items) != 2 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	for _, it := range out.Items {
		if it["rule_code"] != "verification_failed_listed" {
			t.Fatalf("item %v", it)
		}
	}
}

// 合并告警里事件状态不一（一部分已关闭）时链接带 status=all，风控事件页按「全部状态」请求（不带 status）：
// 待复核与已关闭的都要列出来。
func TestAlertNoticeLinkMixedStatus(t *testing.T) {
	kit := settletest.New(t)
	r := New(kit.S, nil)
	var first int64
	for i := 0; i < 2; i++ {
		id, _, err := riskcore.RecordEvent(kit.Ctx, kit.DB, riskcore.Event{RuleCode: "verification_failed_listed", SubjectType: enum.SubjectListing,
			SubjectID: ids.New(), Action: enum.RiskAlert, Evidence: map[string]any{}})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = id
		}
	}
	if _, err := kit.DB.Exec(kit.Ctx, `UPDATE risk_events SET status = $1 WHERE id = $2`, enum.RiskDismissed, first); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/admin/risk-events?view=all&rule_code=verification_failed_listed", nil).
		WithContext(auth.WithStaff(context.Background(), &auth.Session{SubjectID: 42, Role: enum.RoleSuper}))
	rec := httptest.NewRecorder()
	httpx.Handle(r.handleAdminEvents).ServeHTTP(rec, req)
	var out struct {
		Items []map[string]any `json:"items"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil || len(out.Items) != 2 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	st := map[any]bool{}
	for _, it := range out.Items {
		st[it["status"]] = true
	}
	if len(st) != 2 {
		t.Fatalf("statuses %v", st)
	}
}

// 风控规则中文名前后端各一张表（risk.go ruleSummary、web/src/views/admin/admin2/helpers.ts RISK_RULE），
// 键与文字必须一致，免得新规则只登记一边、通知或列表里露出英文代码。
func TestRuleSummaryMatchesWeb(t *testing.T) {
	raw, err := os.ReadFile("../../../web/src/views/admin/admin2/helpers.ts")
	if err != nil {
		t.Skipf("前端源码不在：%v", err)
	}
	src := string(raw)
	start := strings.Index(src, "export const RISK_RULE: Record<string, string> = {")
	if start < 0 {
		t.Fatal("helpers.ts 里找不到 RISK_RULE")
	}
	end := strings.Index(src[start:], "\n}")
	if end < 0 {
		t.Fatal("RISK_RULE 没有结尾")
	}
	web := map[string]string{}
	re := regexp.MustCompile(`(?m)^\s*([a-z0-9_]+):\s*'([^']*)'`)
	for _, m := range re.FindAllStringSubmatch(src[start:start+end], -1) {
		web[m[1]] = m[2]
	}
	if len(web) == 0 {
		t.Fatal("RISK_RULE 解析为空")
	}
	for k, v := range ruleSummary {
		if w, ok := web[k]; !ok {
			t.Errorf("前端 RISK_RULE 缺 %s（%s）", k, v)
		} else if w != v {
			t.Errorf("%s 前后端文字不一致：后端「%s」前端「%s」", k, v, w)
		}
	}
	for k, v := range web {
		if _, ok := ruleSummary[k]; !ok {
			t.Errorf("后端 ruleSummary 缺 %s（%s）", k, v)
		}
	}
}

func TestRuleSummaryFallback(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"verification_failed_listed", "在售挂牌检测未通过"},
		{"engine_cost_mismatch", "计费金额与挂牌价不一致"},
		{"no_such_rule", "其他风控告警"},
	} {
		if got := RuleSummary(c.in); got != c.want {
			t.Errorf("RuleSummary(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	// 列表与详情里的回落不变：没登记的仍显示规则码
	if got := summaryOf("no_such_rule"); got != "no_such_rule" {
		t.Errorf("summaryOf fallback = %q", got)
	}
}
