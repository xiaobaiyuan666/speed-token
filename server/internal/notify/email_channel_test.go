package notify

import (
	"context"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/chancfg"
)

// 后台配置的邮件推送——缺项时报后台的中文字段名（不是环境变量名）；没打开时用环境变量的发件适配器。
func TestEmailFromChannel(t *testing.T) {
	_, err := EmailFromChannel(chancfg.Config{Code: chancfg.Email, Values: map[string]string{"access_key_id": "LTAI"}}, "")
	if err == nil || strings.Contains(err.Error(), "ST_EMAIL_") || !strings.Contains(err.Error(), "发信地址") {
		t.Fatalf("应报中文字段名: %v", err)
	}
	dm, err := aliyunDMFromChannel(chancfg.Config{Code: chancfg.Email, Values: map[string]string{"account_name": "notice@mail.example.com", "access_key_id": "LTAI"},
		Secrets: map[string]string{"access_key_secret": "s3cr3t-value"}}, "")
	if err != nil || dm.Name() != "aliyun" || strings.Contains(dm.cfg.String(), "s3cr3t") {
		t.Fatalf("%v", err)
	}
	// Store 为 nil：原样返回环境变量的适配器
	if s := withChannel(nil, noneEmail{}); s.Name() != "none" {
		t.Fatal(s.Name())
	}
	// 有 Store 但没打开：回落到环境变量的
	e := &dynEmail{live: chancfg.NewLive[EmailSender](nil, chancfg.Email, nil, nil), env: noneEmail{}}
	if _, err := e.SendEmail(context.Background(), EmailMsg{To: "a@b.c"}); err != errEmailUnconfigured || e.Name() != "none" {
		t.Fatalf("%v %s", err, e.Name())
	}
}
