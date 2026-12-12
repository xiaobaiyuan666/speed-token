package kyc

import (
	"context"
	"strings"

	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
)

// orgCode 是企业实名的统一社会信用代码明文（identity_verifications.org_code）：只给企业存，个人证件号仍只存密文。
// 依据：统一社会信用代码是企业登记的公开信息（营业执照、国家企业信用信息公示系统都公开），开票信息 invoice_profiles.tax_no 本来就存明文；
// api 进程只有证件号的加密权限，不存明文就没法在开票信息里带出税号。
func orgCode(kind int16, idNo string) any {
	if kind != enum.IdentityEnterprise || idNo == "" {
		return nil
	}
	return NormalizeIDNo(idNo)
}

// InvoiceDefault 是按当前生效实名给开票信息的默认值。
type InvoiceDefault struct {
	Kind      enum.IdentityKind `json:"kind"`        // individual / enterprise
	Title     string            `json:"title"`       // 实名主体名称（企业全称 / 个人姓名）
	TaxNo     string            `json:"tax_no"`      // 企业的统一社会信用代码；个人、或本功能上线前提交的企业实名为空（只能给尾号）
	TaxNoTail string            `json:"tax_no_tail"` // 企业证件号后 4 位；个人为空
	taxHash   string
}

// InvoiceDefaultFor 返回当前生效实名（APPROVED）的开票默认值；没有生效实名返回 nil。
func InvoiceDefaultFor(ctx context.Context, q db.Querier, userID int64) (*InvoiceDefault, error) {
	r, ok, err := activeRecord(ctx, q, userID, false)
	if err != nil || !ok {
		return nil, err
	}
	out := &InvoiceDefault{Kind: enum.IdentityKind(r.Kind), Title: r.RealName}
	if r.Kind == enum.IdentityEnterprise {
		out.TaxNoTail, out.taxHash = r.IDNoTail, r.IDNoHash
		var code *string
		if err := q.QueryRow(ctx, `SELECT org_code FROM identity_verifications WHERE id = $1`, r.ID).Scan(&code); err != nil {
			return nil, err
		}
		if code != nil {
			out.TaxNo = *code
		}
	}
	return out, nil
}

// Mismatch 返回开票抬头、税号与实名不一致的字段（title / tax_no）。只提示、不拦：开票信息可以和实名不同（如给分公司开票）。
// 企业税号按证件号哈希比（老记录没有明文也能比）；个人不比税号。空税号不算不一致。
func (d *InvoiceDefault) Mismatch(h *crypto.Hasher, title, taxNo string) []string {
	out := []string{}
	if d == nil {
		return out
	}
	if strings.Join(strings.Fields(title), "") != strings.Join(strings.Fields(d.Title), "") {
		out = append(out, "title")
	}
	if t := NormalizeIDNo(taxNo); t != "" && int16(d.Kind) == enum.IdentityEnterprise {
		switch {
		case d.TaxNo != "":
			if t != d.TaxNo {
				out = append(out, "tax_no")
			}
		case h != nil && d.taxHash != "":
			if h.Hash("uscc", t) != d.taxHash {
				out = append(out, "tax_no")
			}
		}
	}
	return out
}
