package settings

import (
	"context"
	"strings"
)

// SiteInfoKey 是站点信息（页脚公示的备案号、许可证号、亮照链接、投诉方式、规则中心）。
// 管理员在后台「系统设置 › 渠道与站点 › 站点信息」里填，页脚运行时读取；
// 构建参数仍作接口取不到时的回落。经营者全称、投诉电话与邮箱仍以 operator_entity 为准。
const SiteInfoKey = "site_info"

// SiteInfo 是站点信息。未填为空串。
type SiteInfo struct {
	ICPNo            string `json:"icp_no"`            // ICP 备案号
	PSBNo            string `json:"psb_no"`            // 公安联网备案号
	VATSNo           string `json:"vats_no"`           // 增值电信业务经营许可证号
	LicenseURL       string `json:"license_url"`       // 营业执照亮照链接
	ComplaintContact string `json:"complaint_contact"` // 投诉联系方式（运营主体电话、邮箱都没填时才用）
	RulesURL         string `json:"rules_url"`         // 规则中心链接
}

// Site 读站点信息；s 为 nil、键缺失或值不对时返回空（页面渲染不能因此失败）。
func (s *Store) Site(ctx context.Context) SiteInfo {
	var v SiteInfo
	if s != nil {
		_ = s.Get(ctx, SiteInfoKey, &v)
	}
	for _, p := range []*string{&v.ICPNo, &v.PSBNo, &v.VATSNo, &v.LicenseURL, &v.ComplaintContact, &v.RulesURL} {
		*p = strings.TrimSpace(*p)
	}
	return v
}
