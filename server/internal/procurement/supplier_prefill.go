package procurement

import (
	"context"
	"encoding/json"
	"time"

	"speedtoken/server/internal/file"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/pricing"
)

// 新建入驻申请的预填：卖家点「新建申请」时不用再重传营业执照、手填联系人和每行容量报价。
//
//   - 营业执照：沿用企业实名材料里的第一份（企业实名表单第一项就是营业执照），复制成一份「供应商资质」文件。
//     不直接引用实名材料：实名材料只有运营、超管能看，供应商申请还要财务复核。复制失败不影响建草稿，卖家自己上传。
//   - 联系人：企业实名的经办人（姓名、手机、邮箱），角色写「经办人」，设为主联系人。
//   - 可供应资产：在售（LISTED）的开放挂牌，最多 20 行；承诺 RPM / TPM 预填挂牌声明的限速，采购价预填当前挂牌价（固定价）。
//
// 预填只发生在「首次入驻、请求里什么都没填」的时候；资料变更申请仍按 prefill=true 取当前档案。所有预填都可以改。

// onboardPrefill 返回预填好的表单；进程没有对象存储时不复制营业执照（卖家自己上传）。
func (s *Service) onboardPrefill(ctx context.Context, q db.Querier, uid int64, now time.Time) AppForm {
	f := AppForm{Lines: []AppLine{}, PaymentTerms: []string{}, QualFiles: []AppFile{}, Contacts: []AppContact{}}
	var opName, opPhone, opEmail *string
	var mats []byte
	err := q.QueryRow(ctx, `SELECT operator_name, operator_phone, operator_email, materials FROM identity_verifications
		WHERE user_id = $1 AND kind = $2 AND status = $3 ORDER BY decided_at DESC NULLS LAST, id DESC LIMIT 1`,
		uid, enum.IdentityEnterprise, enum.KYCApproved).Scan(&opName, &opPhone, &opEmail, &mats)
	if err != nil && !db.IsNoRows(err) {
		s.warn("supplier prefill: kyc", err)
	}
	if err == nil {
		if opName != nil && *opName != "" {
			c := AppContact{Name: *opName, Role: "经办人", Primary: true}
			if opPhone != nil {
				c.Phone = *opPhone
			}
			if opEmail != nil {
				c.Email = *opEmail
			}
			f.Contacts = append(f.Contacts, c)
		}
		var keys []string
		_ = json.Unmarshal(mats, &keys)
		if len(keys) > 0 {
			if af, ok := s.copyLicense(ctx, q, uid, keys[0], now); ok {
				f.QualFiles = append(f.QualFiles, af)
			}
		}
	}
	rows, err := q.Query(ctx, `SELECT l.id, l.rpm_limit, l.tpm_limit FROM listings l JOIN assets a ON a.id = l.asset_id
		WHERE l.seller_id = $1 AND l.po_item_id IS NULL AND a.deleted_at IS NULL AND l.status = $2 ORDER BY l.model_code, l.id LIMIT $3`,
		uid, enum.ListingListed, appMaxLines)
	if err != nil {
		s.warn("supplier prefill: listings", err)
		return f
	}
	type lr struct {
		id       int64
		rpm, tpm int
	}
	var ls []lr
	for rows.Next() {
		var x lr
		if err := rows.Scan(&x.id, &x.rpm, &x.tpm); err != nil {
			rows.Close()
			s.warn("supplier prefill: listings", err)
			return f
		}
		ls = append(ls, x)
	}
	rows.Close()
	for _, x := range ls {
		l := AppLine{ListingID: ids.Format(ids.Listing, x.id), RPM: x.rpm, TPM: x.tpm, PriceMode: "fixed"}
		if v, err := pricing.PriceAt(ctx, q, x.id, now); err == nil {
			l.CostIn, l.CostOut = int64(v.Prices.In), int64(v.Prices.Out)
			cr, cw := int64(v.Prices.CacheRead), int64(v.Prices.CacheWrite)
			if cr > 0 {
				l.CostCacheRead = &cr
			}
			if cw > 0 {
				l.CostCacheWrite = &cw
			}
		}
		f.Lines = append(f.Lines, l)
	}
	return f
}

// copyLicense 把实名材料复制成卖家自己的「供应商资质」文件。
func (s *Service) copyLicense(ctx context.Context, q db.Querier, uid int64, key string, now time.Time) (AppFile, bool) {
	if s.d.Storage == nil {
		return AppFile{}, false
	}
	src, err := file.ByKey(ctx, q, key)
	if err != nil || src.OwnerType != enum.FileOwnerUser || src.OwnerID != uid || src.Purpose != enum.FileKYC {
		return AppFile{}, false
	}
	rc, err := file.Open(ctx, s.d.Storage, src)
	if err != nil {
		s.warn("supplier prefill: open license", err)
		return AppFile{}, false
	}
	defer rc.Close()
	nf, err := file.Save(ctx, s.d.Storage, q, file.Upload{OwnerType: enum.FileOwnerUser, OwnerID: uid, Purpose: enum.FileSupplierQual,
		Name: src.Name, Body: rc, Now: now})
	if err != nil {
		s.warn("supplier prefill: copy license", err)
		return AppFile{}, false
	}
	name := nf.Name
	if name == "" {
		name = "营业执照（沿用企业实名材料）"
	}
	return AppFile{Key: nf.Key, Kind: "business_license", Name: name}, true
}

func (s *Service) warn(msg string, err error) {
	if s.d.Log != nil {
		s.d.Log.Warn(msg, "err", err)
	}
}

// formEmpty 表示请求里什么都没填（前端「新建申请」发 {}）。
func formEmpty(f AppForm) bool {
	return f.SupplierType == nil && f.Intro == "" && len(f.Lines) == 0 && len(f.PaymentTerms) == 0 && f.TaxRatePPM == nil &&
		len(f.QualFiles) == 0 && len(f.Contacts) == 0
}
