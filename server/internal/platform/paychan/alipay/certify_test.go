package alipay

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"
)

// 身份验证三步。初始化带上姓名、证件号、FACE 场景与跳回页面；开始认证只在本地签名生成地址；查询 passed=T 才算通过。
func TestCertify(t *testing.T) {
	e := newEnv(t, func(m string, biz map[string]any, _ int) gwReply {
		switch m {
		case "alipay.user.certify.open.initialize":
			ip, _ := biz["identity_param"].(map[string]any)
			mc, _ := biz["merchant_config"].(map[string]any)
			if biz["biz_code"] != CertifyBizCode || ip["cert_name"] != "张三" || ip["cert_no"] != "11010119900307001X" || ip["cert_type"] != "IDENTITY_CARD" ||
				mc["return_url"] != "https://www.example.com/account?tab=kyc" || len(biz["outer_order_no"].(string)) != 32 {
				t.Errorf("初始化参数不对: %v", biz)
			}
			return ok(map[string]any{"certify_id": "CERT123"})
		case "alipay.user.certify.open.query":
			if biz["certify_id"] == "CERT123" {
				return ok(map[string]any{"passed": "T"})
			}
			return ok(map[string]any{"passed": "F"})
		}
		t.Errorf("意外的请求 %s", m)
		return ok(nil)
	})
	ctx := context.Background()
	outer := CertifyOuterNo(time.Date(2026, 11, 28, 1, 2, 3, 0, time.UTC))
	if len(outer) != 32 || !strings.HasPrefix(outer, "ST20261128090203") {
		t.Fatalf("outer_order_no %q", outer)
	}
	id, err := e.ch.CertifyStart(ctx, outer, " 张三 ", "11010119900307001x", "https://www.example.com/account?tab=kyc")
	if err != nil || id != "CERT123" {
		t.Fatalf("start %q %v", id, err)
	}
	raw, err := e.ch.CertifyURL(id)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(raw)
	if u.Query().Get("method") != "alipay.user.certify.open.certify" || !strings.Contains(u.Query().Get("biz_content"), "CERT123") || u.Query().Get("sign") == "" {
		t.Fatalf("certify url %s", raw)
	}
	if e.gw.count("alipay.user.certify.open.certify") != 0 {
		t.Fatal("开始认证只在本地生成地址，不发请求")
	}
	if ok, err := e.ch.CertifyQuery(ctx, "CERT123"); err != nil || !ok {
		t.Fatalf("query passed %v %v", ok, err)
	}
	if ok, err := e.ch.CertifyQuery(ctx, "OTHER"); err != nil || ok {
		t.Fatalf("query not passed %v %v", ok, err)
	}
	// 业务错误（如没签约身份验证）→ 返回错误，调用方按服务不可用转人工
	e2 := newEnv(t, func(string, map[string]any, int) gwReply {
		return bizErr("isv.insufficient-isv-permissions", "ISV权限不足")
	})
	if _, err := e2.ch.CertifyStart(ctx, outer, "张三", "11010119900307001X", ""); err == nil {
		t.Fatal("没签约应报错")
	}
	if _, err := e.ch.CertifyStart(ctx, "short", "张三", "1", ""); err == nil {
		t.Fatal("outer_order_no 不是 32 位应报错")
	}
}
