package kycprovider

import (
	"context"
	"errors"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/enum"
)

func TestManualOnly(t *testing.T) {
	var v Verifier = ManualOnly{}
	r, err := v.Verify(context.Background(), Request{Kind: enum.IdentityIndividual, RealName: "张三", IDNo: "110101199003071234"})
	if err != nil || r.Outcome != enum.ProviderNotCalled || r.Provider != "manual" {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := v.Verify(context.Background(), Request{Kind: 9}); err == nil {
		t.Fatal("unknown kind")
	}
	if _, err := (Unconfigured{}).Verify(context.Background(), Request{}); !errors.Is(err, ErrNotConfigured) {
		t.Fatal(err)
	}
}

// 开发假实现按证件号第 15～17 位模拟；生产配置位接入前不发请求（一律服务不可用）。
func TestFakeAndProdConfig(t *testing.T) {
	ctx := context.Background()
	var f Verifier = Fake{}
	ok, err := f.Verify(ctx, Request{Kind: enum.IdentityIndividual, RealName: "张三", IDNo: "110105199003011231"})
	if err != nil || ok.Outcome != enum.ProviderPassed || !ok.AllMatch() || len(ok.Checks) != 2 {
		t.Fatalf("individual ok %+v %v", ok, err)
	}
	bad, _ := f.Verify(ctx, Request{Kind: enum.IdentityIndividual, RealName: "张三", IDNo: "110105199003010001"})
	if bad.Outcome != enum.ProviderFailed || bad.Checks[0].Match {
		t.Fatalf("individual mismatch %+v", bad)
	}
	if _, err := f.Verify(ctx, Request{Kind: enum.IdentityIndividual, IDNo: "110105199003015551"}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unavailable %v", err)
	}
	ent, _ := f.Verify(ctx, Request{Kind: enum.IdentityEnterprise, RealName: "青禾", IDNo: "91110000MA0001123X", LegalPerson: "张三"})
	if ent.Outcome != enum.ProviderPassed || len(ent.Checks) != 4 {
		t.Fatalf("enterprise %+v", ent)
	}
	for code, item := range map[string]string{"000": "name", "111": "legal_person", "222": "reg_status"} {
		r, _ := f.Verify(ctx, Request{Kind: enum.IdentityEnterprise, RealName: "青禾", IDNo: "91110000MA0001" + code + "X", LegalPerson: "张三"})
		var failed []string
		for _, c := range r.Checks {
			if !c.Match {
				failed = append(failed, c.Item)
			}
		}
		if r.Outcome != enum.ProviderFailed || len(failed) != 1 || failed[0] != item {
			t.Fatalf("%s: %+v", code, r)
		}
	}
	// 证件号只出现脱敏值
	if strings.Contains(ent.Checks[1].Submitted, "91110000") {
		t.Fatalf("uscc not masked %+v", ent.Checks[1])
	}
	// 配置：留空 = 不接；vendor 缺项一次列全；配齐后 Verify 不发请求、服务不可用
	if c, err := ConfigFromEnv(func(string) string { return "" }); err != nil || c.Provider != "" {
		t.Fatalf("empty %+v %v", c, err)
	}
	if _, err := ConfigFromEnv(func(k string) string { return map[string]string{"ST_KYC_PROVIDER": "vendor"}[k] }); err == nil ||
		!strings.Contains(err.Error(), "ST_KYC_ENDPOINT") || !strings.Contains(err.Error(), "ST_KYC_APP_ID") {
		t.Fatalf("missing %v", err)
	}
	if _, err := ConfigFromEnv(func(k string) string { return map[string]string{"ST_KYC_PROVIDER": "other"}[k] }); err == nil {
		t.Fatal("bad provider")
	}
	env := map[string]string{"ST_KYC_PROVIDER": "vendor", "ST_KYC_ENDPOINT": "https://kyc.example.com", "ST_KYC_APP_ID": "a", "ST_KYC_APP_SECRET": "s3cret"}
	c, err := ConfigFromEnv(func(k string) string { return env[k] })
	if err != nil || strings.Contains(c.String(), "s3cret") {
		t.Fatalf("config %v %s", err, c.String())
	}
	if _, err := New(c).Verify(ctx, Request{Kind: enum.IdentityIndividual}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("vendor must be unavailable before integration: %v", err)
	}
	if New(Config{}).Name() != "unconfigured" {
		t.Fatal("empty config should be Unconfigured")
	}
}
