package settlement

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/accountverify"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

func TestPayoutSafeSummary(t *testing.T) {
	for _, tc := range []struct {
		provider string
		outcome  accountverify.Outcome
		source   string
		contains string
	}{
		{"unconfigured", accountverify.OutcomeUnavailable, "unconfigured", "未接入"},
		{"fake", accountverify.OutcomeMatched, "fake", "一致"},
		{"bank-test", accountverify.OutcomeUnavailable, "provider", "超时"},
		{"bank-test", accountverify.OutcomeBounced, "provider", "退票"},
		{"bank-test", accountverify.OutcomeMatched, "provider", "一致"},
	} {
		src, note := payoutChannelSummary(accountverify.Result{Provider: tc.provider, Outcome: tc.outcome, Note: "timeout sample-private-detail"})
		if src != tc.source || !strings.Contains(note, tc.contains) || strings.Contains(note, "sample-private-detail") {
			t.Fatalf("unsafe or incorrect summary: %s %s", src, note)
		}
	}
}

func TestPayoutHistoryFlow(t *testing.T) {
	k := newKit(t)
	k.s.AccountVerify = accountverify.Fake{}
	seller := k.user(enum.KYCEnterprise, "a", true)
	other := k.user(enum.KYCEnterprise, "b", true)
	kind := enum.AccountCorporate
	pa, err := k.s.CreatePayoutAccount(k.ctx, seller, PayoutInput{HolderName: ptr(k.name(seller)), BankName: ptr("演示行"),
		AccountKind: &kind, AccountNo: ptr("1234567812345555")})
	if err != nil {
		t.Fatal(err)
	}
	id, err := ids.Parse(ids.PayoutAccount, pa.ID)
	if err != nil {
		t.Fatal(err)
	}
	if pa.ChannelSource == nil || *pa.ChannelSource != "fake" || *pa.ChannelNote != "核验渠道超时" ||
		*pa.VerifyMethod != "kyc_name_match" || strings.Contains(*pa.VerifyNote, "未接入") {
		t.Fatalf("timeout distinguished from no provider: %+v", pa)
	}
	finance := &Staff{ID: 22, Role: enum.RoleFinance}
	path := map[string]string{"id": pa.ID}
	history := func(uid int64, staff *Staff, query string, want int) httpx.List[PayoutHistoryItem] {
		t.Helper()
		handler := k.s.handleSellerPayoutHistory
		if staff != nil {
			handler = k.s.handleAdminPayoutHistory
		}
		rec := k.call(httpx.Handle(handler), "GET", "/"+query, "", uid, staff, path)
		if rec.Code != want {
			t.Fatalf("history status: %d %s", rec.Code, rec.Body)
		}
		var page httpx.List[PayoutHistoryItem]
		if want == http.StatusOK {
			for _, bad := range []string{"12345678", "演示行", "internal-only", "auto_basis", "account_no", "actor_id", "request_id"} {
				if strings.Contains(rec.Body.String(), bad) {
					t.Fatalf("exposed audit field %q", bad)
				}
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
				t.Fatal(err)
			}
		}
		return page
	}
	history(other, nil, "", http.StatusNotFound)
	history(0, nil, "", http.StatusUnauthorized)
	history(0, &Staff{ID: 3, Role: enum.RoleOperator}, "", http.StatusForbidden)
	history(seller, nil, "?page_size=0", http.StatusBadRequest)
	initial := history(seller, nil, "", http.StatusOK)
	if initial.Total != 2 || initial.Items[0].Event != "verified" || initial.Items[0].Method != "kyc_name_match" ||
		initial.Items[0].ChannelSource != "fake" || !initial.Items[0].TimedOut || initial.Items[1].Event != "created" {
		t.Fatalf("initial history: %+v", initial)
	}
	// 只设置默认，不抹掉依据，也不生成新的核验节点。
	if _, err := k.s.UpdatePayoutAccount(k.ctx, seller, id, PayoutInput{IsDefault: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	k.clk.Set(k.clk.Now().Add(time.Minute))
	pending, err := k.s.UpdatePayoutAccount(k.ctx, seller, id, PayoutInput{BankName: ptr("演示行新支行")})
	if err != nil {
		t.Fatal(err)
	}
	if pending.ChannelOutcome != nil || pending.ChannelNote != nil || pending.ChannelCheckedAt != nil || pending.ChannelSource != nil ||
		pending.VerifiedAt != nil || pending.VerifyMethod != nil || pending.VerifyNote != nil || pending.Status.Code() != "pending" {
		t.Fatalf("new details retained stale verification: %+v", pending)
	}
	stale := fmt.Sprintf(`{"expected_changed_at":%q,"expected_status":"pending","result":"verified","method":"phone"}`, pa.ChangedAt.Format(time.RFC3339Nano))
	if rec := k.call(httpx.Handle(k.s.handleAdminVerifyPayout), "POST", "/", stale, 0, finance, path); rec.Code != http.StatusConflict {
		t.Fatalf("stale review: %d %s", rec.Code, rec.Body)
	}
	if _, err := k.s.AdminVerifyPayout(k.ctx, *finance, id, "failed", "phone", "internal-only"); err != nil {
		t.Fatal(err)
	}
	k.clk.Set(k.clk.Now().Add(time.Minute))
	mismatched, err := k.s.UpdatePayoutAccount(k.ctx, seller, id, PayoutInput{AccountNo: ptr("1234567812340000")})
	if err != nil || mismatched.Status.Code() != "pending" || *mismatched.ChannelOutcome != "mismatched" {
		t.Fatalf("mismatch: %v %+v", err, mismatched)
	}
	verified := fmt.Sprintf(`{"expected_changed_at":%q,"expected_status":"pending","result":"verified","method":"voucher"}`, mismatched.ChangedAt.Format(time.RFC3339Nano))
	for _, want := range []int{http.StatusOK, http.StatusConflict} {
		if rec := k.call(httpx.Handle(k.s.handleAdminVerifyPayout), "POST", "/", verified, 0, finance, path); rec.Code != want {
			t.Fatalf("finance review: %d %s", rec.Code, rec.Body)
		}
	}
	h := history(0, finance, "", http.StatusOK)
	if h.Total != 7 || h.Items[0].Event != "verified" || h.Items[0].Method != "voucher" || h.Items[0].ChannelSource != "" ||
		h.Items[1].Event != "review" || h.Items[1].ChannelOutcome != "mismatched" || h.Items[3].Event != "failed" ||
		h.Items[4].Event != "changed" || h.Items[4].Reason != "number_missing" {
		t.Fatalf("history after account changes and manual review: %+v", h)
	}
	if page := history(seller, nil, "?page=2&page_size=3", http.StatusOK); page.Total != 7 || len(page.Items) != 3 || page.Items[0] != h.Items[3] {
		t.Fatalf("unexpected pagination: %+v", page)
	}
	// 模拟旧记录，不能把旧字段中的渠道错误原文暴露给卖家，也不能将前一版资料的结果当作当前回执。
	k.exec(`UPDATE payout_accounts SET channel_source = NULL, channel_note = 'internal-only', channel_checked_at = changed_at - interval '1 minute' WHERE id = $1`, id)
	items, err := k.s.ListPayoutAccounts(k.ctx, seller)
	if err != nil || len(items) != 1 || items[0].ChannelOutcome != nil || items[0].ChannelNote != nil || *items[0].VerifyMethod != "voucher" {
		t.Fatalf("legacy stale receipt: %v %+v", err, items)
	}
}
