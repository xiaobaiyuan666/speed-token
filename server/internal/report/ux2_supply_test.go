package report

import (
	"context"
	"testing"

	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// upstreamPlatformOf 给卖家建一个上游平台，并把资产挂成它的分组（只写本测试用到的列）。
func upstreamPlatformOf(t *testing.T, f *fixture, seller, assetID int64) int64 {
	t.Helper()
	pid := ids.New()
	if _, err := f.d.DB.Exec(context.Background(), `INSERT INTO supplier_platforms (id, seller_id, name, base_url, base_host, status, recharge_fx_ppm, markup_ppm)
		VALUES ($1, $2, 'relayUp', 'https://up.example.com', 'up.example.com', 2, 7200000, 100000)`, pid, seller); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.DB.Exec(context.Background(), `UPDATE assets SET platform_id = $2, group_name = '默认分组', cost_mult_ppm = 800000 WHERE id = $1`, assetID, pid); err != nil {
		t.Fatal(err)
	}
	return pid
}

// 平台自营（托管）账号收到的上游类站内信，同时写成员工通知「上游平台」发给超管（第三方卖家的不发）；
// 降幅异常待确认进待办「上游待确认」，只给超管，落到上游平台页。
func TestUpstreamStaffNotesAndTodo(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	sup := staffRow(t, f, "sup", enum.RoleSuper)
	ops := staffRow(t, f, "ops", enum.RoleOperator)
	for _, x := range []struct {
		user  int64
		kind  notify.Kind
		title string
	}{
		{f.selfOp, notify.KindUpstreamBalance, "上游余额不足：relayUp"},
		{f.selfOp, notify.KindUpstreamLoss, "挂牌暂停已超过 1 小时：qwen-max"},
		{f.selfOp, notify.KindDisputeToReply, "不同步的站内信"},
		{f.seller, notify.KindUpstreamBalance, "第三方卖家的上游余额"},
	} {
		if _, err := notify.Send(bg, p, notify.Message{UserID: x.user, Kind: x.kind, Title: x.title, Body: "说明"}); err != nil {
			t.Fatal(err)
		}
	}
	n := &staffNotifier{h: f.h}
	staff := []staffMember{{id: sup, role: enum.RoleSuper}, {id: ops, role: enum.RoleOperator}}
	notes, err := n.upstreamNotes(bg, staff, f.now)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 2 {
		t.Fatalf("notes %+v", notes)
	}
	for _, x := range notes {
		if x.staff != sup || x.kind != "upstream" || x.target != UpstreamNoteTarget || x.title[:len("上游平台：")] != "上游平台：" {
			t.Fatalf("note %+v", x)
		}
		ins, err := n.save(bg, x, f.now)
		if err != nil || !ins {
			t.Fatalf("save %v %v", ins, err)
		}
		// 同一条站内信只写一次
		if ins, err := n.save(bg, x, f.now); err != nil || ins {
			t.Fatalf("dedupe %v %v", ins, err)
		}
	}
	var cnt int
	if err := p.QueryRow(bg, `SELECT count(*) FROM staff_notifications WHERE kind = 'upstream' AND staff_id = $1`, sup).Scan(&cnt); err != nil || cnt != 2 {
		t.Fatalf("rows %d %v", cnt, err)
	}
	// 已给每个超管写过的站内信在 LIMIT 之前排除，再取为空
	if again, err := n.upstreamNotes(bg, staff, f.now); err != nil || len(again) != 0 {
		t.Fatalf("again %+v %v", again, err)
	}

	// 待办「上游待确认」：自营分组有未确认的降幅异常
	var aSelf int64
	if err := p.QueryRow(bg, `SELECT asset_id FROM listings WHERE id = $1`, f.lB).Scan(&aSelf); err != nil {
		t.Fatal(err)
	}
	upstreamPlatformOf(t, f, f.selfOp, aSelf)
	cid := ids.New()
	if _, err := p.Exec(bg, `INSERT INTO upstream_cost_changes (id, asset_id, seller_id, source, old_mult_ppm, new_mult_ppm, new_peak_ppm, anomaly, detected_at, confirmed_at)
		VALUES ($1, $2, $3, 3, 800000, 300000, 1000000, true, $4, $4)`, cid, aSelf, f.selfOp, f.now); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exec(bg, `UPDATE assets SET cost_anomaly_change_id = $2 WHERE id = $1`, aSelf, cid); err != nil {
		t.Fatal(err)
	}
	find := func(view roleView, me int64) *AdminTodo {
		items, err := f.h.adminTodos(bg, f.now, view, me)
		if err != nil {
			t.Fatal(err)
		}
		for i := range items {
			if items[i].Type == "upstream_pending" {
				return &items[i]
			}
		}
		return nil
	}
	td := find(viewOf(enum.RoleSuper), sup)
	if td == nil || td.Count != 1 || td.Breakdown["anomaly"] != 1 || td.Target != "/admin/upstream-platforms?focus=pending" || td.OldestAt == nil {
		t.Fatalf("todo %+v", td)
	}
	if find(viewOf(enum.RoleOperator), ops) != nil {
		t.Fatal("ops must not see upstream_pending")
	}
	if todoTitle("upstream_pending") != "上游待确认" {
		t.Fatal("title")
	}
}

// 自营毛利 = 自营成交额 − 按挂牌成本算出的上游成本；成本未知的挂牌不计入毛利、单列其成交额；第三方成交不算。
func TestSelfOpProfit(t *testing.T) {
	f := setup(t)
	f.seed(t)
	f.rollAll(t)
	bg := context.Background()
	s := span{From: f.today, To: f.today}
	// 自营资产不是上游平台分组：成本未知
	sp, err := f.h.selfOpProfit(bg, s, f.now)
	if err != nil {
		t.Fatal(err)
	}
	if sp.Gross != 1_200 || sp.CostUnknownGross != 1_200 || sp.CostedGross != 0 || sp.Cost != 0 || sp.MarginPPM != nil ||
		sp.UnknownByReason["not_upstream"] != 1_200 || sp.NoFeeRule {
		t.Fatalf("unknown %+v", sp)
	}
	// 挂成上游平台分组（倍率 0.8、汇率 7.2）并给模型填美元基准价（输入 $1、输出 $2 / 百万 token）
	var aSelf int64
	if err := f.d.DB.QueryRow(bg, `SELECT asset_id FROM listings WHERE id = $1`, f.lB).Scan(&aSelf); err != nil {
		t.Fatal(err)
	}
	upstreamPlatformOf(t, f, f.selfOp, aSelf)
	if _, err := f.d.DB.Exec(bg, `UPDATE models_catalog SET cost_basis_usd_in = 1000000, cost_basis_usd_out = 2000000 WHERE model_code = 'qwen-max'`); err != nil {
		t.Fatal(err)
	}
	// 没有生效的平台默认服务费率时自营挂牌按 0 费率计算成本（成本与费率无关），标记 NoFeeRule，不报错
	if sp, err := f.h.selfOpProfit(bg, s, f.now); err != nil || sp.CostUnknownGross != 0 || sp.CostedGross != 1_200 || sp.Cost != 1_728 || !sp.NoFeeRule {
		t.Fatalf("no fee rule %+v %v", sp, err)
	}
	if _, err := f.d.DB.Exec(bg, `INSERT INTO service_fee_rules (id, scope, scope_id, rate_ppm, effective_from, status) VALUES ($1, 1, 0, 80000, '2026-01-01', 2)`, ids.New()); err != nil {
		t.Fatal(err)
	}
	sp, err = f.h.selfOpProfit(bg, s, f.now)
	if err != nil {
		t.Fatal(err)
	}
	// 成本单价：输入 1 × 0.8 × 7.2 = ¥5.76 / 百万，输出 ¥11.52 / 百万；100 + 100 token → 576 + 1152 = 1728 微元
	if sp.Gross != 1_200 || sp.CostedGross != 1_200 || sp.CostUnknownGross != 0 || sp.Cost != 1_728 || sp.Profit != -528 ||
		sp.MarginPPM == nil || *sp.MarginPPM != -440_000 || sp.NoFeeRule {
		t.Fatalf("costed %+v", sp)
	}
}
