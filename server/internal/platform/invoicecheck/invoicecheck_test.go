package invoicecheck

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func q(number string) Query {
	return Query{Code: "", Number: number, Date: time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC), Amount: 100_000_000, Tax: 6_000_000, Total: 106_000_000}
}

var exp = Expect{Total: 106_000_000, SellerName: "某某科技有限公司", SellerTaxID: "1234", BuyerName: "平台公司", BuyerTaxID: "91310000MA1TEST00X"}

func TestFakeOutcomes(t *testing.T) {
	ctx := context.Background()
	cases := map[string]Outcome{
		"24440000000000001234": OutcomeMatched,
		"24440000000000000000": OutcomeVoid,
		"24440000000000009999": OutcomeRed,
		"24440000000000004444": OutcomeNotFound,
		"24440000000000005555": OutcomeUnavailable,
		"24440000000000008888": OutcomeMismatched,
		"24440000000000007777": OutcomeMismatched,
		"24440000000000006666": OutcomeMismatched,
	}
	for no, want := range cases {
		v := Check(ctx, Fake{}, q(no), exp)
		if v.Outcome != want {
			t.Fatalf("%s: outcome %v want %v (%v)", no, v.Outcome, want, v.Reasons)
		}
		if want != OutcomeMatched && len(v.Reasons) == 0 {
			t.Fatalf("%s: no reasons", no)
		}
		if v.Result.Provider != "fake" {
			t.Fatalf("%s: provider %q", no, v.Result.Provider)
		}
	}
	v := Check(ctx, Fake{}, q("24440000000000008888"), exp)
	if !strings.Contains(strings.Join(v.Reasons, "；"), "价税合计：填写 ¥106.00，票面 ¥107.00") {
		t.Fatalf("8888 reasons %v", v.Reasons)
	}
	v = Check(ctx, Fake{}, q("24440000000000007777"), exp)
	if !strings.Contains(strings.Join(v.Reasons, "；"), "开票方") {
		t.Fatalf("7777 reasons %v", v.Reasons)
	}
}

func TestCompareRules(t *testing.T) {
	base := Result{Status: StatusNormal, Seller: Party{Name: "某某科技有限公司", TaxID: "91110000000001234"}, Buyer: Party{Name: "平台公司", TaxID: "91310000MA1TEST00X"},
		Amount: 100_000_000, Tax: 6_000_000, Total: 106_000_000, Date: time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)}
	if v := Compare(q("1"), exp, base); v.Outcome != OutcomeMatched || len(v.Notes) != 0 {
		t.Fatalf("matched %+v", v)
	}
	// 全角括号、空格不影响名称比对
	r := base
	r.Seller.Name = "某某科技 有限公司"
	if v := Compare(q("1"), exp, r); v.Outcome != OutcomeMatched {
		t.Fatalf("normalized name %+v", v)
	}
	r = base
	r.Date = r.Date.AddDate(0, 0, 1)
	if v := Compare(q("1"), exp, r); v.Outcome != OutcomeMismatched || !strings.Contains(v.Reasons[0], "开票日期") {
		t.Fatalf("date %+v", v)
	}
	// 价税合计与对账单应付净额不等
	e := exp
	e.Total = 100_000_000
	if v := Compare(q("1"), e, base); v.Outcome != OutcomeMismatched {
		t.Fatalf("net payable %+v", v)
	}
	// 没有档案、没设置平台开票信息：不比，写注明，结论是「需人工核对」而不是「查验一致」
	if v := Compare(q("1"), Expect{Total: 106_000_000}, base); v.Outcome != OutcomeUnchecked || len(v.Notes) != 2 {
		t.Fatalf("notes %+v", v)
	}
	// 只缺开票方（老采购单没有供应商档案）或只缺购买方，也不算一致
	e = exp
	e.SellerName, e.SellerTaxID = "", ""
	if v := Compare(q("1"), e, base); v.Outcome != OutcomeUnchecked || len(v.Notes) != 1 {
		t.Fatalf("no seller %+v", v)
	}
	e = exp
	e.BuyerName, e.BuyerTaxID = "", ""
	if v := Compare(q("1"), e, base); v.Outcome != OutcomeUnchecked {
		t.Fatalf("no buyer %+v", v)
	}
	// 缺依据但别的项不一致：仍是查验不符（拦截优先）
	r = base
	r.Total = 107_000_000
	if v := Compare(q("1"), Expect{Total: 106_000_000}, r); v.Outcome != OutcomeMismatched {
		t.Fatalf("mismatch wins %+v", v)
	}
	if !strings.Contains(Compare(q("1"), Expect{Total: 106_000_000}, base).Summary(), "未比开票方名称") {
		t.Fatal("summary should mention manual seller check")
	}
}

func TestUnconfiguredAndProdNeverCall(t *testing.T) {
	ctx := context.Background()
	for _, v := range []Verifier{Unconfigured{}, &ChinaTax{}, &Vendor{}} {
		_, err := v.Verify(ctx, q("1"))
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("%s: err %v", v.Name(), err)
		}
		if got := Check(ctx, v, q("1"), exp); got.Outcome != OutcomeUnavailable {
			t.Fatalf("%s: outcome %v", v.Name(), got.Outcome)
		}
	}
	if Check(ctx, nil, q("1"), exp).Outcome != OutcomeUnavailable {
		t.Fatal("nil verifier should be unavailable")
	}
}

func TestConfigFromEnv(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	c, err := ConfigFromEnv(env(map[string]string{}))
	if err != nil || c.Provider != "" || New(c).Name() != "unconfigured" {
		t.Fatalf("empty: %v %+v", err, c)
	}
	if _, err := ConfigFromEnv(env(map[string]string{"ST_INVOICE_VERIFY_PROVIDER": "other"})); err == nil {
		t.Fatal("bad provider accepted")
	}
	_, err = ConfigFromEnv(env(map[string]string{"ST_INVOICE_VERIFY_PROVIDER": "chinatax", "ST_INVOICE_VERIFY_ENDPOINT": "http://x"}))
	if err == nil || !strings.Contains(err.Error(), "https") || !strings.Contains(err.Error(), "APP_ID") || !strings.Contains(err.Error(), "TAX_ID") {
		t.Fatalf("missing fields listed together: %v", err)
	}
	dir := t.TempDir()
	f := filepath.Join(dir, "secret")
	if err := os.WriteFile(f, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err = ConfigFromEnv(env(map[string]string{"ST_INVOICE_VERIFY_PROVIDER": "vendor", "ST_INVOICE_VERIFY_ENDPOINT": "https://api.example.com",
		"ST_INVOICE_VERIFY_APP_ID": "app", "ST_INVOICE_VERIFY_APP_SECRET_FILE": f, "ST_INVOICE_VERIFY_TIMEOUT_MS": "3000"}))
	if err != nil || c.AppSecret != "s3cret" || c.Timeout != 3*time.Second || New(c).Name() != "vendor" {
		t.Fatalf("vendor: %v %+v", err, c)
	}
	if strings.Contains(c.String(), "s3cret") {
		t.Fatal("config string leaks secret")
	}
}
