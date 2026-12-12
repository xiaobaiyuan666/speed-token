package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// pauseRecorder 是 asset 暂停能力的替身：记录调用并在同一事务里改挂牌状态（模拟 asset 的行为）。
type pauseRecorder struct {
	mu    sync.Mutex
	calls []string
}

func (p *pauseRecorder) hook(ctx context.Context, tx pgx.Tx, sellerID int64, reason string) (int, error) {
	p.mu.Lock()
	p.calls = append(p.calls, reason)
	p.mu.Unlock()
	tag, err := tx.Exec(ctx, `UPDATE listings SET status = 6, pause_reason = $2 WHERE seller_id = $1 AND status = 4`, sellerID, reason)
	return int(tag.RowsAffected()), err
}

func TestUserListAndMasking(t *testing.T) {
	e := newEnv(t)
	_, ops := e.as(enum.RoleOperator)
	_, fin := e.as(enum.RoleFinance)
	seller := e.mkUser("13800001234", enum.SellerApproved)
	e.mkUser("13800005678", -1)
	e.mkListing(seller, enum.ListingListed, 1)
	e.mkListing(seller, enum.ListingPaused, 1)

	var list struct {
		Items []userDTO `json:"items"`
		Total int64     `json:"total"`
	}
	fin.expect("GET", "/api/admin/users?keyword=1234", nil, 200).decode(t, &list)
	if list.Total != 1 {
		t.Fatalf("tail search %+v", list)
	}
	u := list.Items[0]
	if u.ID != ids.Format(ids.User, seller) || u.PhoneMasked != "138****1234" || u.ListedCount != 1 || u.SellStatus != enum.SellerStatus(enum.SellerApproved) ||
		u.Amounts.Masked || u.Amounts.Values["cash_micros"] != 1_500_000_000 || u.Amounts.Values["income_payable_micros"] != 250_000_000_000 {
		t.Fatalf("finance row %+v", u)
	}
	// 运营：金额只给量级
	ops.expect("GET", "/api/admin/users?keyword=13800001234", nil, 200).decode(t, &list)
	u = list.Items[0]
	if !u.Amounts.Masked || u.Amounts.Values != nil || u.Amounts.Magnitudes["cash_micros"] != "lt_10k" || u.Amounts.Magnitudes["income_payable_micros"] != "gte_100k" ||
		u.Amounts.Magnitudes["gift_micros"] != "lt_100" {
		t.Fatalf("ops row %+v", u.Amounts)
	}
	raw := ops.expect("GET", "/api/admin/users?keyword=13800001234", nil, 200).Body
	if json.Valid(raw) && containsAny(string(raw), "1500000000", "250000000000") {
		t.Fatal("ops response leaks exact amounts")
	}
	ops.expect("GET", "/api/admin/users?sell_status=approved", nil, 200).decode(t, &list)
	if list.Total != 1 {
		t.Fatalf("sell_status filter %d", list.Total)
	}
	ops.expect("GET", "/api/admin/users?status=active&kyc_type=individual", nil, 200).decode(t, &list)
	if list.Total != 2 {
		t.Fatalf("status filter %d", list.Total)
	}
	ops.expect("GET", "/api/admin/users?sell_status=bogus", nil, 400)
	// 按企业名称（包含）/ 个人实名姓名（完全一致）搜索；列表带企业名称
	e.exec(`INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status, decided_at)
		VALUES ($1, $2, 2, '上海示例科技有限公司', '\x00', '1234', 'h1', 3, now())`, ids.New(), seller)
	ops.expect("GET", "/api/admin/users?keyword=示例科技", nil, 200).decode(t, &list)
	if list.Total != 1 || list.Items[0].EnterpriseName == nil || *list.Items[0].EnterpriseName != "上海示例科技有限公司" {
		t.Fatalf("enterprise search %+v", list)
	}
	ops.expect("GET", "/api/admin/users?keyword=abc", nil, 200).decode(t, &list)
	if list.Total != 0 {
		t.Fatalf("no match %d", list.Total)
	}
	ops.expect("GET", "/api/admin/users?keyword=a", nil, 400)
	ops.expect("GET", "/api/admin/users?keyword=12345", nil, 400)
	e.exec(`DELETE FROM identity_verifications WHERE user_id = $1`, seller) // 下面的详情断言按「未提交实名」写

	var d userDetailDTO
	fin.expect("GET", "/api/admin/users/"+ids.Format(ids.User, seller), nil, 200).decode(t, &d)
	if d.SellerProfile == nil || d.SellerProfile.HoldDays != 8 || d.SellerProfile.AutoApprove != nil || d.ListingCounts["listed"] != 1 || d.ListingCounts["paused"] != 1 ||
		d.AmountDetail.Values["cash_refundable_micros"] != 1_500_000_000 || d.KYC != nil || d.PendingProfileChange != nil {
		t.Fatalf("detail %+v", d)
	}
	fin.expect("GET", "/api/admin/users/usr_0000000000001", nil, 404)
	fin.expect("GET", "/api/admin/users/lst_0000000000001", nil, 404)
}

func containsAny(s string, subs ...string) bool {
	for _, x := range subs {
		if strings.Contains(s, x) {
			return true
		}
	}
	return false
}

// cookieReq 把录下的 Set-Cookie 放进一个新请求（读会话用）。
func cookieReq(rec *httptest.ResponseRecorder) *http.Request {
	r := httptest.NewRequest("GET", "/", nil)
	for _, c := range rec.Result().Cookies() {
		r.AddCookie(c)
	}
	return r
}

func TestUserDisableEnable(t *testing.T) {
	e := newEnv(t)
	rec := &pauseRecorder{}
	e.h.hooks.PauseSellerListings = rec.hook
	_, ops := e.as(enum.RoleOperator)
	uid := e.mkUser("13800000001", enum.SellerApproved)
	lid := e.mkListing(uid, enum.ListingListed, 1)
	path := "/api/admin/users/" + ids.Format(ids.User, uid)

	// 用户有一个登录会话
	ck := httptest.NewRecorder()
	if _, err := e.d.Sessions.Create(context.Background(), ck, e.d.Sessions.User, uid, 0); err != nil {
		t.Fatal(err)
	}
	ops.expect("POST", path+"/disable", map[string]string{}, 400) // 必填原因
	var res userActionResp
	ops.expect("POST", path+"/disable", map[string]string{"reason": "盗刷"}, 200).decode(t, &res)
	if res.User.Status != enum.UserStatus(enum.UserDisabled) || !res.Effects.SessionsRevoked || res.Effects.ListingsPaused == nil || *res.Effects.ListingsPaused != 1 {
		t.Fatalf("disable %+v", res)
	}
	if len(rec.calls) != 1 || rec.calls[0] != enum.PauseAccountDisabled {
		t.Fatalf("hook %+v", rec.calls)
	}
	if n := e.count(`SELECT count(*) FROM listings WHERE id = $1 AND status = 6`, lid); n != 1 {
		t.Fatal("listing not paused in same tx")
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'user.disable' AND after->>'reason' = '盗刷' AND actor_type = 2`); n != 1 {
		t.Fatalf("audit %d", n)
	}
	// 会话已注销
	if s, _ := e.d.Sessions.Load(context.Background(), cookieReq(ck), e.d.Sessions.User); s != nil {
		t.Fatal("user session survived disable")
	}
	if r := ops.do("POST", path+"/disable", map[string]string{"reason": "again"}); r.Status != 409 {
		t.Fatalf("disable twice %d", r.Status)
	}
	// 卖家自己暂停的挂牌：启用账号时不能跟着恢复（只恢复 account_disabled 暂停的）
	selfPaused := e.mkListing(uid, enum.ListingPaused, 1)
	ops.expect("POST", path+"/enable", map[string]string{"reason": "误判"}, 200).decode(t, &res)
	if res.User.Status != enum.UserStatus(enum.UserActive) {
		t.Fatalf("enable %+v", res.User)
	}
	// 启用账号后恢复因禁用而暂停的挂牌
	if n := e.count(`SELECT count(*) FROM listings WHERE id = $1 AND status = 4`, lid); n != 1 {
		t.Fatal("listing paused by disable must auto-resume")
	}
	if res.Effects.ListingsResumed == nil || *res.Effects.ListingsResumed != 1 {
		t.Fatalf("resumed %+v", res.Effects.ListingsResumed)
	}
	if n := e.count(`SELECT count(*) FROM listings WHERE id = $1 AND status = 6`, selfPaused); n != 1 {
		t.Fatal("seller-paused listing must stay paused")
	}
	if r := ops.do("POST", path+"/enable", map[string]string{"reason": "again"}); r.Status != 409 {
		t.Fatalf("enable twice %d", r.Status)
	}
	// 注销的账号不能禁用、启用
	e.exec(`UPDATE users SET status = 3 WHERE id = $1`, uid)
	if r := ops.do("POST", path+"/disable", map[string]string{"reason": "x"}); r.Status != 409 {
		t.Fatalf("closed disable %d", r.Status)
	}
	if r := ops.do("POST", path+"/enable", map[string]string{"reason": "x"}); r.Status != 409 {
		t.Fatalf("closed enable %d", r.Status)
	}
	ops.expect("POST", "/api/admin/users/usr_0000000000001/disable", map[string]string{"reason": "x"}, 404)
}

func TestUserDisableWithoutAssetHook(t *testing.T) {
	e := newEnv(t)
	e.h.hooks.PauseSellerListings = nil // newHandler 默认接 asset；这里验证未接上时的降级
	_, ops := e.as(enum.RoleOperator)
	uid := e.mkUser("13800000002", -1)
	var res userActionResp
	ops.expect("POST", "/api/admin/users/"+ids.Format(ids.User, uid)+"/disable", map[string]string{"reason": "x"}, 200).decode(t, &res)
	if res.Effects.ListingsPaused != nil || !res.Effects.ListingPausePending {
		t.Fatalf("effects %+v", res.Effects)
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'user.disable'`); n != 1 {
		t.Fatalf("audit %d", n)
	}
}

func TestUserSellFreeze(t *testing.T) {
	e := newEnv(t)
	rec := &pauseRecorder{}
	e.h.hooks.PauseSellerListings = rec.hook
	_, ops := e.as(enum.RoleOperator)
	seller := e.mkUser("13800000003", enum.SellerApproved)
	buyer := e.mkUser("13800000004", enum.SellerNone)
	noProfile := e.mkUser("13800000005", -1)
	e.mkListing(seller, enum.ListingListed, 1)

	for _, u := range []int64{buyer, noProfile} {
		if r := ops.do("POST", "/api/admin/users/"+ids.Format(ids.User, u)+"/sell-freeze", map[string]string{"reason": "x"}); r.Status != 409 {
			t.Fatalf("freeze non-seller %d", r.Status)
		}
	}
	path := "/api/admin/users/" + ids.Format(ids.User, seller)
	if r := ops.do("POST", path+"/sell-unfreeze", map[string]string{"reason": "x"}); r.Status != 409 {
		t.Fatalf("unfreeze not frozen %d", r.Status)
	}
	var res userActionResp
	ops.expect("POST", path+"/sell-freeze", map[string]string{"reason": "质量违约"}, 200).decode(t, &res)
	if res.User.SellStatus != enum.SellerStatus(enum.SellerFrozen) || res.User.SellFrozenReason == nil || *res.User.SellFrozenReason != "质量违约" ||
		res.User.Status != enum.UserStatus(enum.UserActive) || res.Effects.SessionsRevoked || *res.Effects.ListingsPaused != 1 {
		t.Fatalf("freeze %+v", res)
	}
	if rec.calls[0] != enum.PauseSellerFrozen {
		t.Fatalf("hook reason %v", rec.calls)
	}
	if n := e.count(`SELECT count(*) FROM users WHERE id = $1 AND can_sell = false`, seller); n != 1 {
		t.Fatal("can_sell must be false while frozen")
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'seller.freeze' AND object_id = $1`, ids.Format(ids.User, seller)); n != 1 {
		t.Fatalf("freeze audit %d", n)
	}
	if r := ops.do("POST", path+"/sell-freeze", map[string]string{"reason": "x"}); r.Status != 409 {
		t.Fatalf("freeze twice %d", r.Status)
	}
	ops.expect("POST", path+"/sell-unfreeze", map[string]string{"reason": "整改完成"}, 200).decode(t, &res)
	if res.User.SellStatus != enum.SellerStatus(enum.SellerApproved) || res.User.SellFrozenReason != nil || res.User.ListedCount != 0 {
		t.Fatalf("unfreeze %+v", res.User)
	}
}

func TestUserConcurrentDisable(t *testing.T) {
	e := newEnv(t)
	_, ops := e.as(enum.RoleOperator)
	uid := e.mkUser("13800000006", -1)
	path := "/api/admin/users/" + ids.Format(ids.User, uid) + "/disable"
	res := make(chan int, 4)
	for i := 0; i < 4; i++ {
		go func() { res <- ops.do("POST", path, map[string]string{"reason": "x"}).Status }()
	}
	ok := 0
	for i := 0; i < 4; i++ {
		switch s := <-res; s {
		case 200:
			ok++
		case 409:
		default:
			t.Fatalf("status %d", s)
		}
	}
	if ok != 1 || e.count(`SELECT count(*) FROM audit_logs WHERE action = 'user.disable'`) != 1 {
		t.Fatalf("ok=%d", ok)
	}
}

func TestSellerProfileChangeReview(t *testing.T) {
	e := newEnv(t)
	_, ops := e.as(enum.RoleOperator)
	supA, ca := e.as(enum.RoleSuper)
	_, cb := e.as(enum.RoleSuper)
	uid := e.mkUser("13800000007", enum.SellerApproved)
	e.exec(`UPDATE seller_profiles SET auto_approve = false WHERE user_id = $1`, uid)
	uref := ids.Format(ids.User, uid)
	path := "/api/admin/users/" + uref + "/seller-profile"

	ops.expect("PATCH", path, map[string]any{"hold_days": 10}, 400)                                      // 必填原因
	ops.expect("PATCH", path, map[string]any{"reason": "x"}, 400)                                        // 没有字段
	ops.expect("PATCH", path, map[string]any{"auto_approve": true, "reason": "x"}, 400)                  // 只有两档
	ops.expect("PATCH", path, map[string]any{"hold_days": 16, "reason": "x"}, 400)                       // > hold_days_max
	ops.expect("PATCH", path, map[string]any{"hold_days": 7, "reason": "x"}, 400)                        // < 8
	ops.expect("PATCH", path, map[string]any{"listing_limit": -1, "reason": "x"}, 400)                   // < 0
	ops.expect("PATCH", path, map[string]any{"hold_days": 8, "auto_approve": false, "reason": "x"}, 400) // 与当前相同
	ops.expect("PATCH", "/api/admin/users/usr_0000000000001/seller-profile", map[string]any{"hold_days": 9, "reason": "x"}, 404)
	nop := e.mkUser("13800000008", -1)
	ops.expect("PATCH", "/api/admin/users/"+ids.Format(ids.User, nop)+"/seller-profile", map[string]any{"hold_days": 9, "reason": "x"}, 409)

	// auto_approve: null（跟随全局）与 hold_days：生成待复核单，不改档案
	var ch sellerProfileChange
	ops.expect("PATCH", path, map[string]any{"hold_days": 10, "auto_approve": nil, "listing_limit": 5, "reason": "表现良好"}, 202).decode(t, &ch)
	var changes map[string]any
	_ = json.Unmarshal(ch.Changes, &changes)
	if v, ok := changes["auto_approve"]; !ok || v != nil || changes["hold_days"] != float64(10) || changes["listing_limit"] != nil {
		t.Fatalf("changes %s", ch.Changes)
	}
	if n := e.count(`SELECT count(*) FROM seller_profiles WHERE user_id = $1 AND hold_days = 8 AND auto_approve = false`, uid); n != 1 {
		t.Fatal("applied before review")
	}
	if r := ops.do("PATCH", path, map[string]any{"hold_days": 11, "reason": "x"}); r.Status != 409 {
		t.Fatalf("second pending %d", r.Status)
	}
	var d userDetailDTO
	ops.expect("GET", "/api/admin/users/"+uref, nil, 200).decode(t, &d)
	if d.PendingProfileChange == nil || d.PendingProfileChange.ID != ch.ID {
		t.Fatalf("detail pending %+v", d.PendingProfileChange)
	}
	cb.expect("POST", path+"/review", map[string]any{"approve": false}, 400) // 驳回必填意见
	var done sellerProfileChange
	ca.expect("POST", path+"/review", map[string]any{"approve": true, "opinion": "ok"}, 200).decode(t, &done)
	if done.Status != enum.ApprovalStatus(enum.ApprovalApproved) || *done.ReviewedBy != supA.Ref {
		t.Fatalf("done %+v", done)
	}
	if n := e.count(`SELECT count(*) FROM seller_profiles WHERE user_id = $1 AND hold_days = 10 AND auto_approve IS NULL AND listing_limit = 5`, uid); n != 1 {
		t.Fatal("not applied")
	}
	if r := ca.do("POST", path+"/review", map[string]any{"approve": true}); r.Status != 404 {
		t.Fatalf("no pending %d", r.Status)
	}

	// 超管自己发起的即刻生效（记为已通过，审计带 approval.one_step）
	var one sellerProfileChange
	ca.expect("PATCH", path, map[string]any{"listing_limit": 20, "reason": "扩容"}, 200).decode(t, &one)
	if one.Status != enum.ApprovalStatus(enum.ApprovalApproved) || one.ReviewedBy == nil || *one.ReviewedBy != supA.Ref {
		t.Fatalf("super one step %+v", one)
	}
	if n := e.count(`SELECT count(*) FROM seller_profiles WHERE user_id = $1 AND listing_limit = 20`, uid); n != 1 {
		t.Fatal("super change not applied")
	}
	if e.count(`SELECT count(*) FROM audit_logs WHERE action = 'approval.one_step' AND object_id = $1`, uref) != 1 {
		t.Fatal("missing one_step audit")
	}
	// 运营发起、被改过的不能通过
	ops.expect("PATCH", path, map[string]any{"listing_limit": 30, "reason": "扩容"}, 202)
	e.exec(`UPDATE seller_profiles SET listing_limit = 6 WHERE user_id = $1`, uid)
	if r := cb.do("POST", path+"/review", map[string]any{"approve": true}); r.Status != 409 {
		t.Fatalf("stale %d %s", r.Status, r.Body)
	}
	cb.expect("POST", path+"/review", map[string]any{"approve": false, "opinion": "数据已变"}, 200)

	var list struct {
		Items []sellerProfileChange `json:"items"`
		Total int64                 `json:"total"`
	}
	ops.expect("GET", "/api/admin/seller-profile-changes?user_id="+uref, nil, 200).decode(t, &list)
	if list.Total != 3 {
		t.Fatalf("list %d", list.Total)
	}
	ops.expect("GET", "/api/admin/seller-profile-changes?status=rejected", nil, 200).decode(t, &list)
	if list.Total != 1 {
		t.Fatalf("rejected %d", list.Total)
	}
	for _, a := range []string{"seller_profile.change_request", "seller_profile.change_approve", "seller_profile.change_reject"} {
		if e.count(`SELECT count(*) FROM audit_logs WHERE action = $1 AND object_id = $2`, a, uref) == 0 {
			t.Errorf("missing audit %s", a)
		}
	}
	// 单管理员模式：运营发起也即刻生效
	dbtest.SingleAdmin(t, e.pool, true)
	ops.expect("PATCH", path, map[string]any{"hold_days": 9, "reason": "单管理员一步生效"}, 200)
	if n := e.count(`SELECT count(*) FROM seller_profiles WHERE user_id = $1 AND hold_days = 9`, uid); n != 1 {
		t.Fatal("single admin change not applied")
	}
	// 「复核人不能是发起人」原来库里也有 CHECK；单管理员模式起改由应用层按开关判断（迁移 20261129000101 去掉了 CHECK），
	// 开关关着时上面的接口照旧 403（本测试 dbtest 默认关着单管理员模式）。
}

func TestSellerProfileConcurrentPatch(t *testing.T) {
	e := newEnv(t)
	_, ops := e.as(enum.RoleOperator)
	uid := e.mkUser("13800000009", enum.SellerApproved)
	path := "/api/admin/users/" + ids.Format(ids.User, uid) + "/seller-profile"
	res := make(chan int, 5)
	for i := 0; i < 5; i++ {
		go func(i int) { res <- ops.do("PATCH", path, map[string]any{"hold_days": 9 + i, "reason": "x"}).Status }(i)
	}
	ok := 0
	for i := 0; i < 5; i++ {
		if s := <-res; s == 202 {
			ok++
		} else if s != 409 {
			t.Fatalf("status %d", s)
		}
	}
	if ok != 1 {
		t.Fatalf("accepted %d", ok)
	}
}

func TestMagnitudeAndMasks(t *testing.T) {
	cases := map[int64]string{-1: "negative", 0: "zero", 99_999_999: "lt_100", 100_000_000: "lt_1k", 9_999_999_999: "lt_10k",
		10_000_000_000: "lt_100k", 100_000_000_000: "gte_100k"}
	for m, want := range cases {
		if got := magnitude(m); got != want {
			t.Errorf("magnitude(%d) = %s want %s", m, got, want)
		}
	}
	if maskName("张三") != "张*" || maskName("北京云栈科技有限公司") != "北******司" || maskName("") != "" {
		t.Fatalf("maskName %q %q", maskName("张三"), maskName("北京云栈科技有限公司"))
	}
	em := "alice@example.com"
	if *maskEmail(&em) != "a***@example.com" || maskEmail(nil) != nil {
		t.Fatal("maskEmail")
	}
	p, err := parseProfileFields([]byte(`{"auto_approve": null}`))
	if err != nil || !p.AutoApproveSet || p.AutoApprove != nil {
		t.Fatalf("null auto_approve %+v %v", p, err)
	}
	p, _ = parseProfileFields([]byte(`{"hold_days": 9}`))
	if p.AutoApproveSet || *p.HoldDays != 9 {
		t.Fatalf("absent auto_approve %+v", p)
	}
	if b, _ := json.Marshal(p); string(b) != `{"hold_days":9}` {
		t.Fatalf("marshal %s", b)
	}
}

// 集成修复：newHandler 默认接 asset.PauseSellerListings，禁用账号时在售挂牌在同一事务里暂停并进网关拦截名单。
func TestUserDisablePausesListingsViaAsset(t *testing.T) {
	e := newEnv(t)
	_, ops := e.as(enum.RoleOperator)
	uid := e.mkUser("13800000009", enum.SellerApproved)
	lid := e.mkListing(uid, enum.ListingListed, 1)
	var res userActionResp
	ops.expect("POST", "/api/admin/users/"+ids.Format(ids.User, uid)+"/disable", map[string]string{"reason": "盗刷"}, 200).decode(t, &res)
	if res.Effects.ListingPausePending || res.Effects.ListingsPaused == nil || *res.Effects.ListingsPaused != 1 {
		t.Fatalf("effects %+v", res.Effects)
	}
	if n := e.count(`SELECT count(*) FROM listings WHERE id = $1 AND status = $2 AND pause_reason = $3`, lid, enum.ListingPaused, enum.PauseAccountDisabled); n != 1 {
		t.Fatal("listing not paused by asset")
	}
	if n := e.count(`SELECT count(*) FROM engine_sync_tasks WHERE object_id = $1`, ids.Format(ids.Listing, lid)); n == 0 {
		t.Fatal("no deployment sync task enqueued")
	}
}
