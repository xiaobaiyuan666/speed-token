package promo

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/httpx"
)

// call 直接调处理函数（会话放进 context，路由与鉴权由 app.Router 负责，这里只测处理逻辑与 SQL）。
func (e *env) call(h httpx.HandlerFunc, method, path string, body any, user, staff int64, pathVals map[string]string, out any) int {
	e.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	r := httptest.NewRequest(method, path, &buf)
	r.Header.Set("Content-Type", "application/json")
	ctx := r.Context()
	if user != 0 {
		ctx = auth.WithUser(ctx, &auth.Session{SubjectID: user})
	}
	if staff != 0 {
		ctx = auth.WithStaff(ctx, &auth.Session{SubjectID: staff})
	}
	r = r.WithContext(ctx)
	for k, v := range pathVals {
		r.SetPathValue(k, v)
	}
	w := httptest.NewRecorder()
	httpx.Handle(h).ServeHTTP(w, r)
	if out != nil && w.Code < 300 {
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			e.t.Fatalf("%s %s: %v %s", method, path, err, w.Body.String())
		}
	}
	if w.Code >= 300 && out == nil {
		e.t.Logf("%s %s → %d %s", method, path, w.Code, w.Body.String())
	}
	return w.Code
}

// 接口：建批次（201，带明文码）→ 列表 / 详情 → 兑换 → 我的兑换；邀请页；管理端邀请记录。
func TestPromoHandlers(t *testing.T) {
	e := newEnv(t)
	now := e.clk.Now()
	ops := e.staff()
	var created struct {
		Batch Batch    `json:"batch"`
		Codes []string `json:"codes"`
	}
	if c := e.call(e.s.handleCreateBatch, "POST", "/api/admin/coupon-batches", map[string]any{"name": "接口批次", "amount_micros": 2_000_000,
		"total_count": 2, "valid_from": now.Add(-time.Minute), "valid_to": now.Add(time.Hour), "require_paid": false}, 0, ops, nil, &created); c != http.StatusCreated || len(created.Codes) != 2 || created.Batch.RequirePaid {
		t.Fatalf("create %d %+v", c, created)
	}
	var list struct {
		Items []Batch `json:"items"`
		Total int64   `json:"total"`
	}
	if c := e.call(e.s.handleBatches, "GET", "/api/admin/coupon-batches?status=active", nil, 0, ops, nil, &list); c != 200 || list.Total != 1 || list.Items[0].CreatedBy == nil {
		t.Fatalf("list %d %+v", c, list)
	}
	inviter := e.user(now.Add(-time.Hour), 0)
	friend := e.user(now.Add(-time.Minute), inviter)
	var red RedeemResult
	if c := e.call(e.s.handleRedeem, "POST", "/api/console/wallet/coupons/redeem", map[string]string{"code": created.Codes[0]}, inviter, 0, nil, &red); c != 200 || red.AmountMicros != 2_000_000 {
		t.Fatalf("redeem %d %+v", c, red)
	}
	var mine struct {
		Items []MyCoupon `json:"items"`
	}
	if c := e.call(e.s.handleMyCoupons, "GET", "/api/console/wallet/coupons", nil, inviter, 0, nil, &mine); c != 200 || len(mine.Items) != 1 || mine.Items[0].BatchName != "接口批次" {
		t.Fatalf("mine %d %+v", c, mine)
	}
	var det struct {
		Batch       Batch        `json:"batch"`
		Redemptions []Redemption `json:"redemptions"`
		Denials     []Denial     `json:"denials"`
	}
	if c := e.call(e.s.handleBatchDetail, "GET", "/x", nil, 0, ops, map[string]string{"id": created.Batch.ID}, &det); c != 200 || len(det.Redemptions) != 1 || det.Batch.RedeemedCount != 1 {
		t.Fatalf("detail %d %+v", c, det)
	}
	if c := e.call(e.s.handleDisableBatch, "POST", "/x", map[string]string{"reason": "测试停用"}, 0, ops, map[string]string{"id": created.Batch.ID}, nil); c != 200 {
		t.Fatalf("disable %d", c)
	}
	var inv struct {
		InviteCode string         `json:"invite_code"`
		Enabled    bool           `json:"enabled"`
		Records    []InviteRecord `json:"records"`
		Stats      map[string]int64
	}
	if c := e.call(e.s.handleInvite, "GET", "/api/console/invite", nil, inviter, 0, nil, &inv); c != 200 || !inv.Enabled || len(inv.Records) != 1 || inv.Records[0].Status != "pending" || inv.Stats["invited"] != 1 {
		t.Fatalf("invite %d %+v", c, inv)
	}
	e.paid(inviter, 10_000_000, now.Add(-time.Hour))
	e.paid(friend, 10_000_000, now.Add(-time.Hour))
	if _, err := e.s.ProcessReferrals(e.ctx); err != nil {
		t.Fatal(err)
	}
	if c := e.call(e.s.handleInvite, "GET", "/api/console/invite", nil, inviter, 0, nil, &inv); c != 200 || inv.Records[0].Status != "rewarded" || inv.Records[0].InviterMicros != 2_000_000 {
		t.Fatalf("invite after %d %+v", c, inv)
	}
	var rw struct {
		Items []RewardRow `json:"items"`
		Total int64       `json:"total"`
		Today struct {
			Rewarded int64 `json:"rewarded"`
		} `json:"today"`
	}
	if c := e.call(e.s.handleReferralRewards, "GET", "/api/admin/referral-rewards?status=rewarded", nil, 0, ops, nil, &rw); c != 200 || rw.Total != 1 || rw.Today.Rewarded != 1 || rw.Items[0].OrderID == nil {
		t.Fatalf("rewards %d %+v", c, rw)
	}
	if c := e.call(e.s.handleReferralRewards, "GET", "/api/admin/referral-rewards?status=bad", nil, 0, ops, nil, nil); c != 400 {
		t.Fatalf("bad status %d", c)
	}
}
