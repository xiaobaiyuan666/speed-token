package market

import (
	"context"
	"testing"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/ids"
)

// 管理端新页面（申诉处理、卖家等级、手工调级）卖家名称：昵称 → 企业实名名称 → 脱敏手机号 → 账号 ID；个人实名姓名不用。
func TestAdminAccountNameFallback(t *testing.T) {
	w := buildGradeWorld(t)
	ctx := context.Background()
	p := w.h.d.DB
	kyc := func(uid int64, kind int16, name string, status int16) {
		mustExec(t, w.trustWorld, `INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status, decided_at)
			VALUES ($1, $2, $3, $4, '\x00', '1234', $5, $6, now())`, ids.New(), uid, kind, name, "h"+ids.Encode(ids.New()), status)
	}
	nick, _, _ := w.newSeller(t, "relay-n.example.com", 100, 100)
	mustExec(t, w.trustWorld, `UPDATE users SET nickname = '小白' WHERE id = $1`, nick)
	kyc(nick, 2, "某某科技有限公司", 3)
	ent, _, _ := w.newSeller(t, "relay-e.example.com", 100, 100)
	mustExec(t, w.trustWorld, `UPDATE users SET nickname = '  ' WHERE id = $1`, ent)
	kyc(ent, 2, "未通过的公司", 2)
	kyc(ent, 2, "甲乙科技有限公司", 3)
	ind, _, _ := w.newSeller(t, "relay-i.example.com", 100, 100)
	kyc(ind, 1, "张三", 3)
	bare, _, _ := w.newSeller(t, "relay-b.example.com", 100, 100)
	mustExec(t, w.trustWorld, `UPDATE users SET phone = 'p' || right(id::text, 5) WHERE id = $1`, bare) // 不足 7 位，不当手机号展示

	var indPhone string
	if err := p.QueryRow(ctx, `SELECT phone FROM users WHERE id = $1`, ind).Scan(&indPhone); err != nil {
		t.Fatal(err)
	}
	want := map[int64]string{
		nick: "小白",
		ent:  "甲乙科技有限公司",
		ind:  indPhone[:3] + "****" + indPhone[len(indPhone)-4:],
		bare: ids.Format(ids.User, bare),
	}
	for uid, exp := range want {
		var n *string
		if err := p.QueryRow(ctx, `SELECT `+AdminAccountNameSQL("$1::bigint"), uid).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if got := AccountLabel(n, uid); got != exp {
			t.Fatalf("user %d name %q want %q", uid, got, exp)
		}
	}

	// 卖家等级列表与详情：同口径；关键词能搜企业名称
	if _, _, err := w.h.agg.RecomputeGrades(ctx, true); err != nil {
		t.Fatal(err)
	}
	r := call(t, w.h.adminGrades, w.ops1, "/?keyword=甲乙科技", nil, nil)
	items, _ := r.Body["items"].([]any)
	if r.Code != 200 || len(items) != 1 || items[0].(map[string]any)["display_name"] != "甲乙科技有限公司" {
		t.Fatalf("grade list %d %s", r.Code, r.Raw)
	}
	for uid, exp := range want {
		r = call(t, w.h.adminGradeDetail, w.ops1, "/", map[string]string{"seller_id": ids.Format(ids.User, uid)}, nil)
		if r.Code != 200 || r.Body["display_name"] != exp {
			t.Fatalf("grade detail %d: %d %s want %q", uid, r.Code, r.Raw, exp)
		}
	}
	// 申诉处理列表与详情：没有昵称的企业卖家显示企业名称
	cs := testfx.UserCtx(ctx, ent)
	r = post(t, w.h.createAppeal, cs, nil, map[string]any{"target": "grade", "statement": "对等级整体有异议，请复核"})
	if r.Code != 201 {
		t.Fatalf("create %d %s", r.Code, r.Raw)
	}
	r = call(t, w.h.adminAppeals, w.ops1, "/?seller_id="+ids.Format(ids.User, ent), nil, nil)
	items, _ = r.Body["items"].([]any)
	if r.Code != 200 || len(items) != 1 || items[0].(map[string]any)["seller_name"] != "甲乙科技有限公司" {
		t.Fatalf("appeal list %d %s", r.Code, r.Raw)
	}
	// 卖家本人看不到 seller_name
	r = call(t, w.h.myAppeals, cs, "/", nil, nil)
	if items, _ := r.Body["items"].([]any); r.Code != 200 || len(items) != 1 || items[0].(map[string]any)["seller_name"] != nil {
		t.Fatalf("my appeals leak %d %s", r.Code, r.Raw)
	}
}
