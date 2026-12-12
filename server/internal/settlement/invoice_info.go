package settlement

import (
	"context"
	"net/http"
	"strings"

	"speedtoken/server/internal/platform/httpx"
)

// PlatformInvoiceInfoKey 是系统设置键：平台开票信息（卖家向平台开票时填的购买方信息「卖家开票信息」）。
// 迁移给空值，运营在 「系统设置」填写；开发环境由 seed 填占位值。
const PlatformInvoiceInfoKey = "platform_invoice_info"

// PlatformInvoiceInfo 是平台开票信息（增值税发票的购买方四项）。
type PlatformInvoiceInfo struct {
	Name         string `json:"name"`          // 名称（抬头）
	TaxNo        string `json:"tax_no"`        // 纳税人识别号
	AddressPhone string `json:"address_phone"` // 地址、电话
	BankAccount  string `json:"bank_account"`  // 开户行及账号
}

// platformInvoiceInfo 读平台开票信息；未配置（任一项为空）或读不到返回 nil。
func (s *Service) platformInvoiceInfo(ctx context.Context) *PlatformInvoiceInfo {
	if s.Settings == nil {
		return nil
	}
	var v PlatformInvoiceInfo
	if err := s.Settings.Get(ctx, PlatformInvoiceInfoKey, &v); err != nil {
		return nil
	}
	v.Name, v.TaxNo = strings.TrimSpace(v.Name), strings.TrimSpace(v.TaxNo)
	// 购买方就是运营主体示例公司；名称、税号没单独填时取「运营主体」（统一社会信用代码填了才回落，免得只有名称没有税号）
	if op := s.Settings.Operator(ctx); op.USCC != "" && v.Name == "" && v.TaxNo == "" {
		v.Name, v.TaxNo = op.Name, op.USCC
	}
	v.AddressPhone, v.BankAccount = strings.TrimSpace(v.AddressPhone), strings.TrimSpace(v.BankAccount)
	if v.Name == "" || v.TaxNo == "" || v.AddressPhone == "" || v.BankAccount == "" {
		return nil
	}
	return &v
}

// handlePlatformInvoiceInfo 是 GET /api/console/sell/platform-invoice-info：{"info": {...}}，未配置时 {"info": null}。
// 只读、登录即可看（未开通卖出也能进）。
func (s *Service) handlePlatformInvoiceInfo(w http.ResponseWriter, r *http.Request) error {
	if _, err := userOf(r); err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"info": s.platformInvoiceInfo(r.Context())})
	return nil
}
