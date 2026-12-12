package gateway

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/keyquota"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/redisx"
)

// 项目策略在网关执行（预算、只用官方直连 / 自营、允许的模型、归档）与计量带项目。

// newProject 建一个项目并把 Key 放进去。
func (w *world) newProject(uid, kid int64, name string) int64 {
	w.t.Helper()
	pid := ids.New()
	w.exec(`INSERT INTO projects (id, user_id, name) VALUES ($1, $2, $3)`, pid, uid, name)
	w.exec(`UPDATE api_keys SET project_id = $2 WHERE id = $1`, kid, pid)
	return pid
}

func (w *world) clearProjectCache(pid int64) {
	now := w.g.now()
	for _, p := range []int16{keyquota.PeriodDay, keyquota.PeriodWeek, keyquota.PeriodMonth} {
		s, _ := keyquota.PeriodBounds(p, now)
		w.rdb.Del(w.ctx, projectUsedKey(pid, p, s))
	}
}

func TestA393ProjectBudgetErrText(t *testing.T) {
	reset := time.Date(2026, 12, 1, 0, 0, 0, 0, clock.Shanghai)
	e := projectBudgetErr("研发", keyquota.PeriodMonth, reset.UTC())
	if e.Status != 403 || e.Code != errQuota.Code || !strings.Contains(e.Message, "项目「研发」本月") || !strings.Contains(e.Message, "2026-12-01 00:00") {
		t.Fatalf("%d %s %s", e.Status, e.Code, e.Message)
	}
	c := &caller{ModelScope: []string{"a", "b"}, Project: &projectPolicy{Name: "研发", ModelScope: []string{"b", "c"}}}
	if c.allows("a") || !c.allows("b") || c.allows("c") {
		t.Fatal("key scope ∩ project scope")
	}
	if c.modelErr("c") != errModelNotAllowed {
		t.Fatal("key scope rejects first: generic message")
	}
	if m := c.modelErr("a").Message; !strings.Contains(m, "项目「研发」") {
		t.Fatalf("project rejects: %s", m)
	}
	c = &caller{Project: &projectPolicy{Name: "P", OfficialOnly: true, SelfOnly: true}, SelfOnly: true}
	if !c.officialOnly() || !strings.Contains(c.noOfficialErr().Message, "项目「P」") || !strings.Contains(c.noSelfErr().Message, "项目「P」") {
		t.Fatal("project-only routing restrictions must name the project")
	}
	c.acctSelfOnly, c.AcctRouteSource = true, enum.RouteOfficialOnly
	if c.noSelfErr() != errNoSelfOnly || c.noOfficialErr() != errNoOfficial {
		t.Fatal("account-level settings keep the original message")
	}
}

func TestA393ProjectBudget(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-pj", "ok")
	now := w.fixNow()
	uid, secret, kid := w.buyerKey(rich, keySpec{})
	_, _, kid2 := w.buyerKey(rich, keySpec{}) // 别的账号的 Key：不影响
	_ = kid2
	pid := w.newProject(uid, kid, "研发")
	w.exec(`UPDATE projects SET budget_period = $2, budget_limit_micros = 10000 WHERE id = $1`, pid, keyquota.PeriodDay)
	t.Cleanup(func() { w.clearProjectCache(pid) })
	call := func() resp { return w.do("POST", "/v1/chat/completions", chatBody("m-pj", nil), bearer(secret)) }

	dayStart, dayEnd := keyquota.PeriodBounds(keyquota.PeriodDay, now)
	// 项目今天已入账 6000（记在项目名下的另一把 Key 也算；昨天的不算）
	w.usage(usageRow{Call: "req_pj_y", User: uid, Key: kid, Model: "m-pj", State: enum.BillingCharged, Cost: 50000, At: dayStart.Add(-time.Minute)})
	w.usage(usageRow{Call: "req_pj_1", User: uid, Key: kid, Model: "m-pj", State: enum.BillingCharged, Cost: 6000, At: dayStart.Add(time.Minute)})
	w.exec(`UPDATE usage_records SET project_id = $1 WHERE litellm_call_id IN ('req_pj_y', 'req_pj_1')`, pid)
	if r := call(); r.Status != 200 {
		t.Fatalf("under budget: %d %s", r.Status, r.Body)
	}
	// 项目在途预留计入
	rk := redisx.Key("gw", projResKey(pid))
	w.rdb.Set(w.ctx, rk, 4000, time.Minute)
	r := call()
	w.rdb.Del(w.ctx, rk)
	if r.Status != 403 || r.code() != "key_quota_exceeded" || !strings.Contains(r.Body, "项目「研发」今日") ||
		!strings.Contains(r.Body, dayEnd.In(clock.Shanghai).Format("2006-01-02 15:04")) {
		t.Fatalf("project inflight counted: %d %s", r.Status, r.Body)
	}
	// 已入账达到预算 → 403；不在项目名下的花费（project_id 为空）不算
	w.usage(usageRow{Call: "req_pj_2", User: uid, Key: kid, Model: "m-pj", State: enum.BillingCharged, Cost: 90000, At: dayStart.Add(2 * time.Minute)})
	w.clearProjectCache(pid)
	if r := call(); r.Status != 200 {
		t.Fatalf("unassigned spend must not count: %d %s", r.Status, r.Body)
	}
	w.usage(usageRow{Call: "req_pj_3", User: uid, Key: kid, Model: "m-pj", State: enum.BillingCharged, Cost: 4000, At: dayStart.Add(3 * time.Minute)})
	w.exec(`UPDATE usage_records SET project_id = $1 WHERE litellm_call_id = 'req_pj_3'`, pid)
	w.clearProjectCache(pid)
	if r := call(); r.Status != 403 || r.code() != "key_quota_exceeded" {
		t.Fatalf("project budget exhausted: %d %s", r.Status, r.Body)
	}
	// /v1/credits 带项目预算（同口径）
	cr := w.do("GET", "/v1/credits", nil, bearer(secret))
	var cb struct {
		Project struct {
			ID     string `json:"id"`
			Name   string `json:"name"`
			Budget struct {
				Used  int64 `json:"used_micros"`
				Limit int64 `json:"limit_micros"`
			} `json:"budget"`
		} `json:"project"`
	}
	if err := json.Unmarshal([]byte(cr.Body), &cb); err != nil || cr.Status != 200 || cb.Project.Name != "研发" ||
		cb.Project.Budget.Used != 10000 || cb.Project.Budget.Limit != 10000 || cb.Project.ID != ids.Format(ids.Project, pid) {
		t.Fatalf("credits: %d %s", cr.Status, cr.Body)
	}
	// /v1/usage?scope=project：整个项目的合计
	ur := w.do("GET", "/v1/usage?scope=project", nil, bearer(secret))
	if ur.Status != 200 || !strings.Contains(ur.Body, `"scope":"project"`) || !strings.Contains(ur.Body, `"cost_micros":60000`) {
		t.Fatalf("usage scope=project: %d %s", ur.Status, ur.Body)
	}
	// Key 移出项目：不再受项目预算约束
	w.exec(`UPDATE api_keys SET project_id = NULL WHERE id = $1`, kid)
	if r := call(); r.Status != 200 {
		t.Fatalf("key moved out: %d %s", r.Status, r.Body)
	}
	if r := w.do("GET", "/v1/usage?scope=project", nil, bearer(secret)); r.Status != 400 {
		t.Fatalf("scope=project without project: %d", r.Status)
	}
	// 预算放宽后在途预留释放干净
	w.exec(`UPDATE api_keys SET project_id = $2 WHERE id = $1`, kid, pid)
	w.exec(`UPDATE projects SET budget_period = $2, budget_limit_micros = 100000000 WHERE id = $1`, pid, keyquota.PeriodMonth)
	if r := call(); r.Status != 200 {
		t.Fatalf("wider monthly budget: %d %s", r.Status, r.Body)
	}
	if v := w.g.peek(w.ctx, projResKey(pid)); v != 0 {
		t.Fatalf("project reservation must be released: %d", v)
	}
}

func TestA393ProjectPolicyAndMeter(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-pp"})
	relay := w.listing(listingSpec{Model: "m-pp", Seller: w.seller})
	w.fe.add("m-pp", relay, "ok")
	w.model(modelSpec{Code: "m-pp2"})
	l2 := w.listing(listingSpec{Model: "m-pp2", Seller: w.seller})
	w.fe.add("m-pp2", l2, "ok")
	uid, secret, kid := w.buyerKey(rich, keySpec{})
	pid := w.newProject(uid, kid, "客服机器人")

	// 计量带项目
	r := w.do("POST", "/v1/chat/completions", chatBody("m-pp", nil), bearer(secret))
	if r.Status != 200 {
		t.Fatalf("plain call: %d %s", r.Status, r.Body)
	}
	base := r.Header.Get("X-ST-Request-Id")
	if _, err := FlushMeters(w.ctx, w.pool, w.rdb, "test"); err != nil {
		t.Fatal(err)
	}
	var got *int64
	if err := w.pool.QueryRow(w.ctx, `SELECT project_id FROM request_meters WHERE base_request_id = $1`, base).Scan(&got); err != nil || got == nil || *got != pid {
		t.Fatalf("meter project_id: %v %v", got, err)
	}

	// 允许的模型
	w.exec(`UPDATE projects SET model_scope = '{m-pp2}' WHERE id = $1`, pid)
	r = w.do("POST", "/v1/chat/completions", chatBody("m-pp", nil), bearer(secret))
	if r.Status != 403 || r.code() != "model_not_allowed" || !strings.Contains(r.Body, "项目「客服机器人」") {
		t.Fatalf("project model scope: %d %s", r.Status, r.Body)
	}
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-pp2", nil), bearer(secret)); r.Status != 200 {
		t.Fatalf("allowed model: %d %s", r.Status, r.Body)
	}
	w.exec(`UPDATE projects SET model_scope = NULL WHERE id = $1`, pid)

	// 只用官方直连：只有中转挂牌 → 503，文案点名项目
	w.exec(`UPDATE projects SET official_only = true WHERE id = $1`, pid)
	r = w.do("POST", "/v1/chat/completions", chatBody("m-pp", nil), bearer(secret))
	if r.Status != 503 || r.code() != "no_official_listing" || !strings.Contains(r.Body, "项目「客服机器人」") {
		t.Fatalf("project official-only: %d %s", r.Status, r.Body)
	}
	r = w.do("POST", "/v1/chat/completions", chatBody("m-pp@"+relay.Short, nil), bearer(secret))
	if r.Status != 403 || r.code() != "route_preference_conflict" || !strings.Contains(r.Body, "项目「客服机器人」") {
		t.Fatalf("project official-only pinned relay: %d %s", r.Status, r.Body)
	}
	w.exec(`UPDATE projects SET official_only = false, self_only = true WHERE id = $1`, pid)
	r = w.do("POST", "/v1/chat/completions", chatBody("m-pp", nil), bearer(secret))
	if r.Status != 503 || !strings.Contains(r.Body, "项目「客服机器人」已开启「只用自营挂牌」") {
		t.Fatalf("project self-only: %d %s", r.Status, r.Body)
	}
	w.exec(`UPDATE projects SET self_only = false WHERE id = $1`, pid)

	// 归档项目里的 Key：401
	w.exec(`UPDATE projects SET archived_at = now() WHERE id = $1`, pid)
	r = w.do("POST", "/v1/chat/completions", chatBody("m-pp", nil), bearer(secret))
	if r.Status != 401 || r.code() != "invalid_api_key" || !strings.Contains(r.Body, "已归档") {
		t.Fatalf("archived project: %d %s", r.Status, r.Body)
	}
	// 未分组的 Key 不受影响、计量 project_id 为空
	w.exec(`UPDATE api_keys SET project_id = NULL WHERE id = $1`, kid)
	r = w.do("POST", "/v1/chat/completions", chatBody("m-pp", nil), bearer(secret))
	if r.Status != 200 {
		t.Fatalf("unassigned: %d %s", r.Status, r.Body)
	}
	if _, err := FlushMeters(w.ctx, w.pool, w.rdb, "test"); err != nil {
		t.Fatal(err)
	}
	got = nil
	if err := w.pool.QueryRow(w.ctx, `SELECT project_id FROM request_meters WHERE base_request_id = $1`, r.Header.Get("X-ST-Request-Id")).Scan(&got); err != nil || got != nil {
		t.Fatalf("unassigned meter project_id must be null: %v %v", got, err)
	}
}
