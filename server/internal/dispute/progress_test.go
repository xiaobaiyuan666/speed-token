package dispute

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

func TestDisputeQueues(t *testing.T) {
	e := setup(t)
	e.auto()
	e.set(keyDecideDays, "2")
	list := func(side Viewer, user int64, query string, want int) []DTO {
		t.Helper()
		ctx := auth.WithUser(e.Ctx, &auth.Session{SubjectID: user})
		if side == AsAdmin {
			ctx = auth.WithStaff(e.Ctx, &auth.Session{SubjectID: 9, Role: enum.RoleOperator})
		}
		req := httptest.NewRequest("GET", "/disputes?queue="+query, nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		httpx.Handle(e.d.handleList(side)).ServeHTTP(rec, req)
		if want < 0 && rec.Code == 400 {
			return nil
		}
		var out httpx.List[DTO]
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil || int(out.Total) != want {
			t.Fatalf("queue=%s want %d: %d %s", query, want, rec.Code, rec.Body)
		}
		return out.Items
	}
	var cases []*DTO
	for _, r := range []string{e.r1, e.r2} {
		d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{r}, Reason: enum.DisputeQuality, Statement: "质量"})
		if err != nil {
			t.Fatal(err)
		}
		cases = append(cases, d)
	}
	if len(list(AsSeller, e.seller, "reply&page=2&page_size=1", 2)) != 1 {
		t.Fatal("pagination")
	}
	list(AsSeller, e.other, "reply", 0)
	list(AsSeller, e.seller, "confirm", -1)
	list(AsBuyer, e.buyer, "decide", -1)
	list(AsAdmin, 0, "bogus", -1)
	a, b := e.did(cases[0]), e.did(cases[1])
	d, err := e.d.ReplyWith(e.Ctx, e.seller, a, ReplyInput{Decision: "agree_partial", RefundAmount: 3_000_000})
	if err != nil || d.SellerOffer == nil || d.SellerOffer.BuyerDeadline == nil {
		t.Fatalf("partial %+v %v", d, err)
	}
	list(AsSeller, e.seller, "reply", 1)
	if _, err := e.d.ReplyWith(e.Ctx, e.seller, b, ReplyInput{Reply: "请核查", Decision: "contest"}); err != nil {
		t.Fatal(err)
	}
	list(AsSeller, e.seller, "reply", 0)
	list(AsBuyer, e.buyer, "confirm", 1)
	list(AsBuyer, e.other, "confirm", 0)
	list(AsBuyer, e.buyer, "confirm&reason=overcharge", 0)
	if x := list(AsAdmin, 0, "confirm", 1)[0]; x.ID != d.ID || x.DecisionReminder != nil {
		t.Fatal("no decision while awaiting buyer")
	}
	x := list(AsAdmin, 0, "decide&status=arbitrating", 1)[0]
	if x.ID != cases[1].ID || x.DecisionReminder == nil || !x.DecisionReminder.Equal(AddWorkdays(x.CreatedAt, 2)) {
		t.Fatalf("wrong reminder %+v", x)
	}
	if all := list(AsBuyer, e.buyer, "", 2); all[0].DecisionReminder != nil || all[1].DecisionReminder != nil {
		t.Fatal("internal reminder")
	}
	e.Clk.Set(*d.SellerOffer.BuyerDeadline)
	list(AsBuyer, e.buyer, "confirm", 1)
	e.Clk.Advance(time.Microsecond)
	list(AsBuyer, e.buyer, "confirm", 0)
	list(AsAdmin, 0, "confirm", 1)
	if _, err := e.d.Withdraw(e.Ctx, e.buyer, a); code(err) != "conflict" {
		t.Fatalf("late withdrawal %v", err)
	}
	for _, accept := range []bool{true, false} {
		if _, err := e.d.RespondOffer(e.Ctx, e.buyer, a, accept); code(err) != "conflict" {
			t.Fatalf("late response %v", err)
		}
	}
	for _, want := range []int{1, 0} {
		if n, err := e.d.OfferDeadline(e.Ctx); err != nil || n != want {
			t.Fatalf("deemed %d %v", n, err)
		}
	}
	list(AsAdmin, 0, "decide", 1)
	list(AsAdmin, 0, "confirm", 0)
	if e.Int64("SELECT cash_refundable FROM wallets WHERE user_id=$1", e.buyer) != 3_000_000 {
		t.Fatal("refund")
	}
	e.Invariants()
}
