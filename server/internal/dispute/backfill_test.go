package dispute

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
)

// 卖家单条详情、买家补充材料。

func (e *env) file(owner int64, key string) {
	e.Exec(`INSERT INTO files (id, key, purpose, owner_type, owner_id, mime, size, sha256) VALUES ($1, $2, $3, $4, $5, 'image/png', 1, 'x')`,
		ids.New(), key, enum.FileEvidence, enum.FileOwnerUser, owner)
}

func TestSellerGetDispute(t *testing.T) {
	e := setup(t)
	d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeOvercharge, Statement: "多扣了"})
	if err != nil {
		t.Fatal(err)
	}
	get := func(uid int64) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/api/console/sell/disputes/"+d.ID, nil)
		req.SetPathValue("id", d.ID)
		req = req.WithContext(auth.WithUser(context.Background(), &auth.Session{SubjectID: uid}))
		rec := httptest.NewRecorder()
		httpx.Handle(e.d.handleGet(AsSeller)).ServeHTTP(rec, req)
		return rec
	}
	rec := get(e.seller)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "buyer_id") || !strings.Contains(rec.Body.String(), d.DisputeNo) {
		t.Fatalf("seller get: %d %s", rec.Code, rec.Body)
	}
	if rec := get(e.other); rec.Code != http.StatusNotFound {
		t.Fatalf("other user must get 404: %d", rec.Code)
	}
	if rec := get(e.buyer); rec.Code != http.StatusNotFound {
		t.Fatalf("buyer via seller route must get 404: %d", rec.Code)
	}
}

func TestBuyerEvidenceSupplement(t *testing.T) {
	e := setup(t)
	e.file(e.buyer, "evidence/a.png")
	e.file(e.buyer, "evidence/b.png")
	e.file(e.other, "evidence/other.png")
	d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeOvercharge, EvidenceKeys: []string{"evidence/a.png"}})
	if err != nil {
		t.Fatal(err)
	}
	id, _ := ids.Parse(ids.Dispute, d.ID)
	if len(d.BuyerSupplements) != 0 {
		t.Fatalf("new dispute has no supplements: %+v", d.BuyerSupplements)
	}
	if _, err := e.d.AddBuyerEvidence(e.Ctx, e.buyer, id, " ", nil); code(err) != "invalid_request" {
		t.Fatalf("empty: %v", err)
	}
	if _, err := e.d.AddBuyerEvidence(e.Ctx, e.other, id, "x", nil); code(err) != "not_found" {
		t.Fatalf("not owner: %v", err)
	}
	if _, err := e.d.AddBuyerEvidence(e.Ctx, e.buyer, id, "", []string{"evidence/other.png"}); code(err) != "invalid_request" {
		t.Fatalf("others' file: %v", err)
	}
	out, err := e.d.AddBuyerEvidence(e.Ctx, e.buyer, id, "补一张截图", []string{"evidence/a.png", "evidence/b.png"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.BuyerEvidenceKeys) != 2 || len(out.BuyerSupplements) != 1 || out.BuyerSupplements[0].Note != "补一张截图" ||
		len(out.BuyerSupplements[0].EvidenceKeys) != 1 || out.BuyerSupplements[0].EvidenceKeys[0] != "evidence/b.png" {
		t.Fatalf("merged: %+v / %+v", out.BuyerEvidenceKeys, out.BuyerSupplements)
	}
	if out.Status != enum.DisputeStatus(enum.DisputeOpen) {
		t.Fatalf("status must not change: %v", out.Status)
	}
	if n := e.Int64(`SELECT count(*) FROM audit_logs WHERE action = 'dispute.buyer_evidence'`); n != 1 {
		t.Fatalf("audit: %d", n)
	}
	// HTTP：JSON 外形
	body := `{"note":"再说明一下"}`
	req := httptest.NewRequest("POST", "/api/console/buy/disputes/"+d.ID+"/evidence", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetPathValue("id", d.ID)
	req = req.WithContext(auth.WithUser(context.Background(), &auth.Session{SubjectID: e.buyer}))
	rec := httptest.NewRecorder()
	httpx.Handle(e.d.handleBuyerEvidence).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	if sup, _ := m["buyer_supplements"].([]any); len(sup) != 2 {
		t.Fatalf("supplements: %v", m["buyer_supplements"])
	}
	// 撤回后不能再补充
	if _, err := e.d.Withdraw(e.Ctx, e.buyer, id); err != nil {
		t.Fatal(err)
	}
	if _, err := e.d.AddBuyerEvidence(e.Ctx, e.buyer, id, "x", nil); code(err) != "conflict" {
		t.Fatalf("withdrawn: %v", err)
	}
}

// 平台证据带附加提示词：seller 方式已扣除的附加 token 与承担方式；旧行为 0 / null。
func TestDisputeEvidenceOverhead(t *testing.T) {
	e := setup(t)
	e.Exec(`UPDATE usage_records SET overhead_tokens = 22000, overhead_bearer = 1 WHERE litellm_call_id = $1`, e.r1)
	d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1, e.r2}, Reason: enum.DisputeOvercharge})
	if err != nil {
		t.Fatal(err)
	}
	var ev struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(d.PlatformEvidence, &ev); err != nil {
		t.Fatalf("%s: %v", d.PlatformEvidence, err)
	}
	got := map[string]map[string]any{}
	for _, x := range ev.Items {
		got[x["request_id"].(string)] = x
	}
	if got[e.r1]["overhead_tokens"].(float64) != 22000 || got[e.r1]["overhead_bearer"] != "seller" {
		t.Fatalf("r1 %v", got[e.r1])
	}
	if got[e.r2]["overhead_tokens"].(float64) != 0 || got[e.r2]["overhead_bearer"] != nil {
		t.Fatalf("r2 %v", got[e.r2])
	}
}
