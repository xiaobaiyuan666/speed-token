package alisms

import (
	"testing"

	"speedtoken/server/internal/platform/auth"
)

// 只核对本地映射，不构建发送器，不调用短信服务。
func TestNewDeviceTemplates(t *testing.T) {
	cfg := Config{TemplateCode: "SMS_100000001", TemplateCodes: map[auth.CodePurpose]string{auth.PurposeBind: "SMS_100000004"}}
	for _, p := range []auth.CodePurpose{auth.PurposeKeyCreate, auth.PurposeNotifyEmail} {
		if !knownPurpose(p) || cfg.templateFor(p) != cfg.TemplateCode {
			t.Errorf("通用模板未覆盖 %s", p)
		}
	}
	cfg.TemplateCode = ""
	for _, p := range []auth.CodePurpose{auth.PurposeKeyCreate, auth.PurposeNotifyEmail} {
		if cfg.templateFor(p) != cfg.TemplateCodes[auth.PurposeBind] {
			t.Errorf("分用途模板未覆盖 %s", p)
		}
	}
}
