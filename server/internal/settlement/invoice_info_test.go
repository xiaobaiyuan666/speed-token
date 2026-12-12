package settlement

import (
	"encoding/json"
	"net/http"
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// 平台开票信息（卖家向平台开票）：未配置返回 null，四项齐全才返回；未登录 401。
func TestPlatformInvoiceInfo(t *testing.T) {
	k := newKit(t)
	u := k.user(enum.KYCNone, "u", false) // 未开通卖出也能看
	get := func() (int, *PlatformInvoiceInfo) {
		t.Helper()
		k.s.Settings.Invalidate()
		rec := k.call(httpx.Handle(k.s.handlePlatformInvoiceInfo), http.MethodGet, "/api/console/sell/platform-invoice-info", "", u, nil, nil)
		var out struct {
			Info *PlatformInvoiceInfo `json:"info"`
		}
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if !json.Valid(rec.Body.Bytes()) || !containsKey(rec.Body.Bytes(), "info") {
				t.Fatalf("body %s", rec.Body.String())
			}
		}
		return rec.Code, out.Info
	}
	if code, info := get(); code != 200 || info != nil {
		t.Fatalf("default: %d %+v", code, info)
	}
	k.exec(`UPDATE system_settings SET value = '{"name":"某某科技有限公司","tax_no":"91110000XXXXXXXX","address_phone":"","bank_account":"某银行 123"}' WHERE key = $1`, PlatformInvoiceInfoKey)
	if _, info := get(); info != nil {
		t.Fatalf("partial should be null: %+v", info)
	}
	k.exec(`UPDATE system_settings SET value = '{"name":" 某某科技有限公司 ","tax_no":"91110000XXXXXXXX","address_phone":"北京市 010-1","bank_account":"某银行 123"}' WHERE key = $1`, PlatformInvoiceInfoKey)
	if _, info := get(); info == nil || info.Name != "某某科技有限公司" || info.BankAccount != "某银行 123" {
		t.Fatalf("configured: %+v", info)
	}
	if rec := k.call(httpx.Handle(k.s.handlePlatformInvoiceInfo), http.MethodGet, "/", "", 0, nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous %d", rec.Code)
	}
}

func containsKey(b []byte, key string) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(b, &m) != nil {
		return false
	}
	_, ok := m[key]
	return ok
}
