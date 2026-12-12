package dispute

import (
	"bytes"
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/file"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/storage"
	"speedtoken/server/migrations"
)

// 争议材料双方互相可见（按争议当事人鉴权），时间线按事件先后返回，只给管理端的事件不给双方看。

func (e *env) upload(t *testing.T, owner int64, name string) file.File {
	t.Helper()
	f, err := file.Save(e.Ctx, e.d.Storage, e.DB, file.Upload{OwnerType: enum.FileOwnerUser, OwnerID: owner, Purpose: enum.FileEvidence,
		Name: name, Body: bytes.NewReader(append([]byte("%PDF-1.4\n"), bytes.Repeat([]byte("x"), 100)...)), Now: e.Clk.Now()})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func kinds(evs []Event) string {
	var out []string
	for _, e := range evs {
		out = append(out, e.Kind)
	}
	return strings.Join(out, ",")
}

func TestMaterialsAndTimeline(t *testing.T) {
	e := setup(t)
	st, err := storage.NewLocalDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e.d.Storage = st
	ctx := e.Ctx
	bf := e.upload(t, e.buyer, "截断截图.pdf")
	d, err := e.d.Create(ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeAdulterated, Statement: "疑似换模型",
		EvidenceKeys: []string{bf.Key}})
	if err != nil {
		t.Fatal(err)
	}
	id, _ := ids.Parse(ids.Dispute, d.ID)
	if len(d.BuyerMaterials) != 1 || d.BuyerMaterials[0].Name != "截断截图.pdf" || d.BuyerMaterials[0].Size != bf.Size || d.BuyerMaterials[0].PreviewURL == nil ||
		!strings.HasPrefix(*d.BuyerMaterials[0].PreviewURL, "/api/console/buy/disputes/"+d.ID+"/files/fil_") {
		t.Fatalf("buyer materials %+v", d.BuyerMaterials)
	}
	// 自动转卖家关闭：初筛转人工，原因只给管理端
	if k := kinds(d.Events); k != "created" {
		t.Fatalf("buyer events %s", k)
	}
	// 处理人 5 有后台账号，管理端时间线带用户名
	if _, err := e.DB.Exec(ctx, `INSERT INTO staff (id, username, password_hash, role) VALUES (5, 'ops_five', 'x', 1) ON CONFLICT (id) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	e.Clk.Advance(time.Minute)
	if _, err := e.d.Decide(ctx, 5, id, DecideInput{Decision: "forward", Basis: "转卖家"}); err != nil {
		t.Fatal(err)
	}
	e.Clk.Advance(time.Minute)
	if _, err := e.d.AddBuyerEvidence(ctx, e.buyer, id, "再补一张", []string{e.upload(t, e.buyer, "补充.pdf").Key}); err != nil {
		t.Fatal(err)
	}
	e.Clk.Advance(time.Minute)
	sf := e.upload(t, e.seller, "上游日志.pdf")
	sv, err := e.d.Reply(ctx, e.seller, id, "上游正常", []string{sf.Key})
	if err != nil {
		t.Fatal(err)
	}
	// 卖家能看到买家的材料（名字、大小、经卖家路径的预览地址），看不到买家身份与只给管理端的事件
	if len(sv.BuyerMaterials) != 2 || sv.BuyerMaterials[0].Name != "截断截图.pdf" || !strings.HasPrefix(*sv.BuyerMaterials[0].PreviewURL, "/api/console/sell/disputes/") ||
		sv.BuyerID != nil {
		t.Fatalf("seller view %+v", sv.BuyerMaterials)
	}
	if k := kinds(sv.Events); k != "created,forwarded,buyer_supplement,seller_replied" {
		t.Fatalf("seller events %s", k)
	}
	if ev := sv.Events[2]; ev.Note == nil || *ev.Note != "再补一张" || len(ev.Files) != 1 || ev.Actor != ActorBuyer {
		t.Fatalf("supplement event %+v", ev)
	}
	if ev := sv.Events[3]; len(ev.Files) != 1 || ev.Files[0] != sf.Key || ev.Status == nil || *ev.Status != enum.DisputeStatus(enum.DisputeArbitrating) {
		t.Fatalf("reply event %+v", ev)
	}
	for _, ev := range sv.Events {
		if ev.ActorID != nil || ev.ActorName != nil {
			t.Fatal("actor id only for admin")
		}
	}
	// 管理端：多出系统初筛转人工、加跑抽检（若有挂牌）等，运营转卖家记处理人
	av, err := e.d.dto(ctx, e.DB, mustLoad(t, e, id), AsAdmin)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(kinds(av.Events), "created,triage_manual,forwarded") || av.Events[2].ActorID == nil ||
		*av.Events[2].ActorID != ids.Format(ids.Staff, 5) || av.Events[2].ActorName == nil || *av.Events[2].ActorName != "ops_five" {
		t.Fatalf("admin events %s %+v", kinds(av.Events), av.Events)
	}
	if *av.SellerMaterials[0].PreviewURL != file.AdminURL(sf.ID) {
		t.Fatalf("admin url %+v", av.SellerMaterials)
	}
	// 裁决、复核申请、超管复核都进时间线
	e.Clk.Advance(time.Minute)
	if _, err := e.d.Decide(ctx, 5, id, DecideInput{Decision: "reject", Basis: "证据不足"}); err != nil {
		t.Fatal(err)
	}
	e.Clk.Advance(time.Minute)
	if _, err := e.d.RequestAppeal(ctx, e.seller, id, AsSeller, "不服"); err != nil {
		t.Fatal(err)
	}
	e.Clk.Advance(time.Minute)
	bv, err := e.d.AppealDecide(ctx, 9, id, AppealDecideInput{Conclusion: "维持", Decision: "maintain"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(kinds(bv.Events), "seller_replied,decided,appeal_requested,appeal_decided") {
		t.Fatalf("events %s", kinds(bv.Events))
	}

	// 下载：买家能读卖家的材料，卖家能读买家的；别人、或不在这笔争议里的文件 404
	get := func(v Viewer, uid int64, fid int64) int {
		side := "buy"
		if v == AsSeller {
			side = "sell"
		}
		req := httptest.NewRequest("GET", "/api/console/"+side+"/disputes/"+d.ID+"/files/"+ids.Format(ids.File, fid), nil)
		req.SetPathValue("id", d.ID)
		req.SetPathValue("file_id", ids.Format(ids.File, fid))
		req = req.WithContext(auth.WithUser(context.Background(), &auth.Session{SubjectID: uid}))
		rec := httptest.NewRecorder()
		httpx.Handle(e.d.handleFile(v)).ServeHTTP(rec, req)
		return rec.Code
	}
	if c := get(AsBuyer, e.buyer, sf.ID); c != 200 {
		t.Fatalf("buyer reads seller material %d", c)
	}
	if c := get(AsSeller, e.seller, bf.ID); c != 200 {
		t.Fatalf("seller reads buyer material %d", c)
	}
	if c := get(AsBuyer, e.other, sf.ID); c != 404 {
		t.Fatalf("outsider %d", c)
	}
	if c := get(AsSeller, e.buyer, bf.ID); c != 404 {
		t.Fatalf("buyer via seller path %d", c)
	}
	stray := e.upload(t, e.buyer, "无关.pdf")
	if c := get(AsSeller, e.seller, stray.ID); c != 404 {
		t.Fatalf("file not in dispute %d", c)
	}
}

func TestTimelineReplyTimeoutAndWithdraw(t *testing.T) {
	e := setup(t)
	d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeQuality})
	if err != nil {
		t.Fatal(err)
	}
	id, _ := ids.Parse(ids.Dispute, d.ID)
	if _, err := e.d.Decide(e.Ctx, 5, id, DecideInput{Decision: "forward", Basis: "转卖家"}); err != nil {
		t.Fatal(err)
	}
	e.Clk.Advance(49 * time.Hour)
	if moved, _, err := e.d.ReplyDeadline(e.Ctx); err != nil || moved != 1 {
		t.Fatalf("moved %d %v", moved, err)
	}
	w, err := e.d.Withdraw(e.Ctx, e.buyer, id)
	if err != nil {
		t.Fatal(err)
	}
	if k := kinds(w.Events); k != "created,forwarded,reply_timeout,withdrawn" {
		t.Fatalf("events %s", k)
	}
}

// 迁移回填：模拟迁移前的争议（走完一遍流程后删掉事件），用迁移文件里的回填语句补，核对顺序、动作方与推算标记。
func TestEventsBackfill(t *testing.T) {
	e := setup(t)
	ctx := e.Ctx
	d, err := e.d.Create(ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1, e.r2}, Reason: enum.DisputeQuality, Statement: "x"})
	if err != nil {
		t.Fatal(err)
	}
	id, _ := ids.Parse(ids.Dispute, d.ID)
	steps := []func() error{
		func() error {
			_, err := e.d.Decide(ctx, 5, id, DecideInput{Decision: "forward", Basis: "转卖家"})
			return err
		},
		func() error { _, err := e.d.AddBuyerEvidence(ctx, e.buyer, id, "补充", nil); return err },
		func() error { _, err := e.d.Reply(ctx, e.seller, id, "正常", nil); return err },
		func() error {
			_, err := e.d.Decide(ctx, 5, id, DecideInput{Decision: "partial_refund", Basis: "部分", EvidenceRefs: []string{"status_latency"}, RefundAmount: 1_000_000})
			return err
		},
		func() error { _, err := e.d.RequestAppeal(ctx, e.buyer, id, AsBuyer, "应全额"); return err },
		func() error {
			_, err := e.d.AppealDecide(ctx, 9, id, AppealDecideInput{Conclusion: "维持", Decision: "maintain"})
			return err
		},
	}
	for _, f := range steps {
		e.Clk.Advance(time.Minute)
		if err := f(); err != nil {
			t.Fatal(err)
		}
	}
	live, err := e.d.events(ctx, e.DB, id, AsAdmin)
	if err != nil {
		t.Fatal(err)
	}
	// 模拟迁移前：没有事件、也没有回应时间
	e.Exec(`DELETE FROM dispute_events WHERE dispute_id = $1`, id)
	e.Exec(`UPDATE disputes SET seller_replied_at = NULL WHERE id = $1`, id)
	src, err := migrations.FS.ReadFile("archive/20261120000501_dispute_events.sql")
	if err != nil {
		t.Fatal(err)
	}
	sql := string(src)
	sql = sql[strings.Index(sql, "CREATE TEMP TABLE"):]
	tx, err := e.DB.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, sql); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := e.d.events(ctx, e.DB, id, AsAdmin)
	if err != nil {
		t.Fatal(err)
	}
	want := "created,triage_manual,forwarded,buyer_supplement,seller_replied,decided,appeal_requested,appeal_decided"
	if kinds(live) != want || kinds(got) != want {
		t.Fatalf("live %s\nbackfill %s", kinds(live), kinds(got))
	}
	for i, ev := range got {
		approx := ev.Kind == EvForwarded || ev.Kind == EvSellerReplied // 运营转卖家按期限倒推；没有回应时间按裁决时间
		if ev.TimeApprox != approx || ev.Actor != live[i].Actor {
			t.Fatalf("event %d %+v vs %+v", i, ev, live[i])
		}
		if !approx && !ev.At.Equal(live[i].At) {
			t.Fatalf("event %d time %v vs %v", i, ev.At, live[i].At)
		}
	}
	// 再跑一次不重复补
	tx, _ = e.DB.Begin(ctx)
	if _, err := tx.Exec(ctx, sql); err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit(ctx)
	if n := e.Int64(`SELECT count(*) FROM dispute_events WHERE dispute_id = $1`, id); n != int64(len(strings.Split(want, ","))) {
		t.Fatalf("backfill twice %d", n)
	}
}

// 系统自动动作也进时间线：自动转卖家、卖家同意部分退款、买家不表态视为接受；买家看的时间线里看不到只给管理端的事件。
func TestTimelineAutoPaths(t *testing.T) {
	e := setup(t)
	e.auto()
	d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1, e.r2}, Reason: enum.DisputeQuality, Statement: "质量"})
	if err != nil {
		t.Fatal(err)
	}
	if k := kinds(d.Events); k != "created,forwarded" || d.Events[1].Actor != ActorSystem {
		t.Fatalf("auto forward %s %+v", k, d.Events)
	}
	e.Clk.Advance(time.Minute)
	if _, err := e.d.ReplyWith(e.Ctx, e.seller, e.did(d), ReplyInput{Decision: "agree_partial", RefundAmount: 3_000_000}); err != nil {
		t.Fatal(err)
	}
	e.Clk.Advance(49 * time.Hour)
	if n, err := e.d.OfferDeadline(e.Ctx); err != nil || n != 1 {
		t.Fatalf("deemed %d %v", n, err)
	}
	bv, err := e.d.dto(e.Ctx, e.DB, mustLoad(t, e, e.did(d)), AsBuyer)
	if err != nil {
		t.Fatal(err)
	}
	if k := kinds(bv.Events); k != "created,forwarded,seller_replied,seller_agreed,offer_deemed" {
		t.Fatalf("events %s", k)
	}
	last := bv.Events[len(bv.Events)-1]
	if last.Actor != ActorSystem || last.Status == nil || *last.Status != enum.DisputeStatus(enum.DisputePartialRefund) {
		t.Fatalf("deemed event %+v", last)
	}
}
