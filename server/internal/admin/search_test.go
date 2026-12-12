package admin

import (
	"net/url"
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 顶栏全局搜索（GET /api/admin/search）。

func TestSearchKind(t *testing.T) {
	cases := map[string]string{
		"":                        "",
		"13800001111":             "phone",
		"1111":                    "tail",
		"12345":                   "",
		"123456":                  "short",
		"@abc123":                 "short",
		"abc123":                  "short+text",
		"usr_abc":                 "id:user",
		"USR_abc":                 "id:user",
		"kyc_x":                   "id:kyc",
		"lst_x":                   "id:listing",
		"rev_x":                   "id:review",
		"rco_x":                   "id:recharge_order",
		"rcr_x":                   "id:refund",
		"srq_x":                   "id:settlement_request",
		"stm_x":                   "id:statement",
		"dsp_x":                   "id:dispute",
		"rsk_x":                   "id:risk_event",
		"csh_x":                   "id:content_hit",
		"cas_x":                   "id:case",
		"tap_x":                   "id:trust_appeal",
		"sap_x":                   "id:supplier_app",
		"req_abc":                 "request",
		"RC20261121ABCDEFGHIJKLM": "no:RC",
		"rc20261121abcdefghijklm": "no:RC",
		"RF20261121ABCDEFGHIJKLM": "no:RF",
		"SR20261121ABCDEFGHIJKLM": "no:SR",
		"ST202611ABC123":          "no:ST",
		"DS20261121ABCDEFGHIJKLM": "no:DS",
		"TA20261121ABCDEFGHIJKLM": "no:TA",
		"SA20261121ABCDEFGHIJKLM": "no:SA",
		"测":                       "",
		"测试企业":                    "text",
		"gpt-4o":                  "text",
		"foo_bar":                 "text",
	}
	for q, want := range cases {
		if got := searchKind(q); got != want {
			t.Errorf("searchKind(%q) = %q, want %q", q, got, want)
		}
	}
}

func TestAdminSearch(t *testing.T) {
	e := newEnv(t)
	_, sup := e.as(enum.RoleSuper)
	_, ops := e.as(enum.RoleOperator)
	_, fin := e.as(enum.RoleFinance)

	uid := e.mkUser("13800005678", enum.SellerApproved)
	e.exec(`UPDATE users SET nickname = '搜索测试号' WHERE id = $1`, uid)
	lid := e.mkListing(uid, enum.ListingListed, 1)
	e.exec(`UPDATE listings SET short_code = 'zq9x7a' WHERE id = $1`, lid)
	oid := ids.New()
	e.exec(`INSERT INTO recharge_orders (id, order_no, user_id, amount, channel) VALUES ($1, 'RC20261121SEARCHTEST001', $2, 1000000, 3)`, oid, uid)

	search := func(c *client, q string) []searchHit {
		t.Helper()
		var v struct {
			Items []searchHit `json:"items"`
		}
		c.expect("GET", "/api/admin/search?q="+url.QueryEscape(q), nil, 200).decode(t, &v)
		return v.Items
	}
	one := func(hits []searchHit, typ, id string) {
		t.Helper()
		for _, h := range hits {
			if h.Type == typ && h.ID == id {
				return
			}
		}
		t.Fatalf("没找到 %s %s: %+v", typ, id, hits)
	}
	usr := ids.Format(ids.User, uid)
	lst := ids.Format(ids.Listing, lid)

	// 手机号、尾号、用户 ID、昵称
	hits := search(ops, "13800005678")
	one(hits, "user", usr)
	if hits[0].Title != "搜索测试号" || hits[0].Sub != "138****5678 · "+usr {
		t.Fatalf("手机号脱敏、标题用昵称: %+v", hits[0])
	}
	one(search(ops, "5678"), "user", usr)
	one(search(fin, usr), "user", usr)
	one(search(ops, "搜索测试"), "user", usr)

	// 挂牌短码（运营可见，财务不可见）
	one(search(ops, "@zq9x7a"), "listing", lst)
	one(search(ops, "zq9x7a"), "listing", lst)
	one(search(ops, lst), "listing", lst)
	if len(search(fin, "@zq9x7a")) != 0 {
		t.Fatal("财务看不到挂牌")
	}

	// 充值订单：财务、超管可见，运营不可见；id 是订单号（充值页抽屉认订单号）
	one(search(fin, "rc20261121searchtest001"), "recharge_order", "RC20261121SEARCHTEST001")
	one(search(sup, ids.Format(ids.RechargeOrder, oid)), "recharge_order", "RC20261121SEARCHTEST001")
	if len(search(ops, "RC20261121SEARCHTEST001")) != 0 {
		t.Fatal("运营看不到充值订单")
	}

	// 每一类的查询都能执行（没有数据时为空）
	for _, k := range []ids.Kind{ids.IdentityVerify, ids.ListingReview, ids.RechargeRefund, ids.SettlementRequest, ids.Statement, ids.Dispute,
		ids.RiskEvent, ids.ContentHit, ids.SellerCase, ids.TrustAppeal, ids.SupplierApp} {
		if n := len(search(sup, ids.Format(k, ids.New()))); n != 0 {
			t.Fatalf("%s 应为空: %d", k, n)
		}
	}
	for _, no := range []string{"RF20261121X0000000000001", "SR20261121X0000000000001", "ST202611ABCDEF", "DS20261121X0000000000001", "TA20261121X0000000000001", "SA20261121X0000000000001"} {
		if n := len(search(sup, no)); n != 0 {
			t.Fatalf("%s 应为空: %d", no, n)
		}
	}
	one(search(sup, "m-test"), "listing", lst)

	// 不认识的输入、前缀对但编码坏的 ID：空结果，不报错
	if len(search(sup, "1")) != 0 || len(search(sup, "dsp_!!")) != 0 || len(search(sup, "req_nothing")) != 0 {
		t.Fatal("应为空")
	}
	long := ""
	for i := 0; i < 65; i++ {
		long += "a"
	}
	sup.expect("GET", "/api/admin/search?q="+long, nil, 400)
}
