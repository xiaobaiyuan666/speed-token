package enum

import (
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"testing"
)

func TestCodesRoundTrip(t *testing.T) {
	codeRe := regexp.MustCompile(`^[a-z0-9][a-z0-9_]*$`)
	seen := map[string]bool{}
	for _, tb := range tables {
		if seen[tb.name] {
			t.Fatalf("码表 %s 登记了两次", tb.name)
		}
		seen[tb.name] = true
		if len(tb.order) == 0 {
			t.Fatalf("%s 没有取值", tb.name)
		}
		for _, v := range tb.order {
			c := tb.code(v)
			if !codeRe.MatchString(c) {
				t.Fatalf("%s 的英文码 %q 不是小写下划线", tb.name, c)
			}
			got, err := tb.parse(c)
			if err != nil || got != v {
				t.Fatalf("%s: parse(%q) = %d, %v; want %d", tb.name, c, got, err, v)
			}
		}
	}
	if len(Catalog()) != len(tables) {
		t.Fatal("Catalog 漏了码表")
	}
}

func TestDocumentedCodes(t *testing.T) {
	// 与 03、02 的英文名一致的关键枚举，防止有人误改英文码（对外契约）
	cases := map[string][]string{
		"ListingStatus":    {"draft", "verifying", "pending_review", "listed", "rejected", "paused", "delisted"},
		"RechargeStatus":   {"pending", "paid", "closed", "abnormal", "refunding", "part_refunded", "refunded"},
		"SettlementStatus": {"invoice_pending", "reviewing", "approved", "done", "rejected", "failed", "canceled"},
		"StatementStatus":  {"pending_confirm", "confirmed", "disputed", "locked", "paid", "voided"},
		"DisputeStatus":    {"open", "seller_reply", "arbitrating", "rejected", "partial_refund", "full_refund", "withdrawn"},
		"KYCStatus":        {"pending", "need_more", "approved", "rejected", "expired"},
		"Verdict":          {"pass", "fail", "gray"},
		"UsageSource":      {"upstream", "estimated", "platform", "platform_estimated"},
		"OverheadBearer":   {"seller", "buyer"},
		"ProxyScheme":      {"http", "https", "socks5"},
		"ReviewType":       {"new", "config_change", "key_change", "address_change", "proxy_change"},
		"StaffRole":        {"ops", "finance", "super"},
		"EntryStatus":      {"booked", "reconciled", "released", "reversed"},
	}
	cat := Catalog()
	for name, want := range cases {
		got := cat[name]
		if len(got) != len(want) {
			t.Fatalf("%s = %v, want %v", name, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s = %v, want %v", name, got, want)
			}
		}
	}
}

func TestJSON(t *testing.T) {
	type dto struct {
		Status  ListingStatus     `json:"status"`
		Paused  PausedBy          `json:"paused_by"`
		Role    StaffRole         `json:"role"`
		Verify  VerifyStatus      `json:"verify_status"`
		Holds   HoldFlags         `json:"hold_flags"`
		Source  *UsageSource      `json:"usage_source,omitempty"`
		ByState map[KeyStatus]int `json:"by_state"`
	}
	in := dto{
		Status: ListingStatus(ListingListed), Role: StaffRole(RoleOperator), Verify: VerifyStatus(VerifyNone),
		Holds: HoldFlags(HoldDispute | HoldMismatch), ByState: map[KeyStatus]int{KeyStatus(KeyEnabled): 2},
	}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"status":"listed","paused_by":null,"role":"ops","verify_status":"none","hold_flags":["dispute","mismatch"],"by_state":{"enabled":2}}`
	if string(b) != want {
		t.Fatalf("got %s\nwant %s", b, want)
	}
	var out dto
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if int16(out.Status) != ListingListed || out.Paused != 0 || int16(out.Holds) != HoldDispute|HoldMismatch || out.ByState[KeyStatus(KeyEnabled)] != 2 {
		t.Fatalf("round trip: %+v", out)
	}

	// 未定义的非零值不能编码（不让数字漏到前端）
	if _, err := json.Marshal(ListingStatus(99)); err == nil {
		t.Fatal("未定义取值应编码失败")
	}
	// 数字、未知码不能解码
	var s ListingStatus
	if err := json.Unmarshal([]byte(`4`), &s); err == nil {
		t.Fatal("数字应解码失败")
	}
	err = json.Unmarshal([]byte(`"bogus"`), &s)
	var pe *ParseError
	if !errors.As(err, &pe) || pe.Enum != "ListingStatus" {
		t.Fatalf("未知码应返回 ParseError: %v", err)
	}
	if HoldFlags(0).String() != "" {
		t.Fatal("空位图")
	}
	if b, _ := json.Marshal(HoldFlags(0)); string(b) != "[]" {
		t.Fatalf("空位图应编码为 []: %s", b)
	}
}

func TestParseAndString(t *testing.T) {
	v, err := ParseRechargeStatus("part_refunded")
	if err != nil || v != RechargePartRefunded {
		t.Fatal(v, err)
	}
	if _, err := ParseRechargeStatus("PAID"); err == nil {
		t.Fatal("英文码区分大小写")
	}
	if ListingStatus(ListingPaused).String() != "paused" || ListingStatus(42).String() != "ListingStatus(42)" || ListingStatus(42).Code() != "" {
		t.Fatal("String/Code")
	}
	if !UsageSource(UsagePlatformEstimated).Valid() || UsageSource(0).Valid() {
		t.Fatal("Valid")
	}
	q, _ := url.ParseQuery("status=listed")
	var s ListingStatus
	if err := s.UnmarshalText([]byte(q.Get("status"))); err != nil || int16(s) != ListingListed {
		t.Fatal("UnmarshalText", err)
	}
	if _, err := ParseHoldFlags("dispute", "nope"); err == nil {
		t.Fatal("未知 hold flag")
	}
}
