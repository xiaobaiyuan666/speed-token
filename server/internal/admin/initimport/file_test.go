package initimport

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
)

const examplePath = "../../../../deploy/prod/init-import.example.json"

func mustParse(t *testing.T, raw string) *File {
	t.Helper()
	f, err := Parse([]byte(raw), t.TempDir())
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return f
}

func problemsOf(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		t.Fatal("expected problems, got nil")
	}
	return err.Error()
}

// 示例模板：默认拒绝（example、示例文案、example-* 版本、示例出处）；开发环境放宽后能完整解析。
func TestExampleTemplate(t *testing.T) {
	raw, err := os.ReadFile(examplePath)
	if err != nil {
		t.Fatal(err)
	}
	f, err := Parse(raw, filepath.Dir(examplePath))
	if err != nil {
		t.Fatal(err)
	}
	msg := problemsOf(t, func() error { _, err := Build(f, Options{}); return err }())
	for _, want := range []string{"示例模板", "example-1", "ref_source 还是示例数据", ExampleMarker} {
		if !strings.Contains(msg, want) {
			t.Errorf("problems should mention %q:\n%s", want, msg)
		}
	}
	p, err := Build(f, Options{AllowExample: true})
	if err != nil {
		t.Fatal(err)
	}
	s := p.Summary()
	if s != (Summary{Models: 2, Endpoints: 2, PlatformFee: true, Agreements: 3, Disclosures: 1}) {
		t.Fatalf("summary %+v", s)
	}
	if p.Fee.RatePPM != 80_000 || p.Fee.MinRatePPM != 30_000 {
		t.Fatalf("fee %+v", p.Fee)
	}
	ds := p.Models[0]
	if int64(ds.RefPriceIn) != 2_000_000 || int64(ds.RefPriceOut) != 8_000_000 || int64(ds.RefPriceCacheRead) != 500_000 ||
		int64(ds.RefPriceCacheWrite) != 2_000_000 || ds.LowBalanceThreshold <= 0 || ds.MeterRebill {
		t.Fatalf("deepseek %+v", ds.Model)
	}
	if p.Endpoints[1].ProviderPrefix != "openai" || p.Endpoints[1].Status != enum.EndpointEnabled {
		t.Fatalf("endpoint %+v", p.Endpoints[1])
	}
	privacy := p.Agreements[2]
	if privacy.Kind != enum.AgreementKind(enum.AgreementPrivacy) || !strings.Contains(privacy.Content, "content_file") {
		t.Fatalf("privacy content_file not inlined: %+v", privacy)
	}
	// 落进待复核单的 payload 不再引用文件（复核时服务器上不一定有那份文件）
	b, _ := json.Marshal(f)
	if strings.Contains(string(b), `"content_file"`) {
		t.Fatal("payload still references content_file")
	}
}

func TestParseStrict(t *testing.T) {
	// 价格写成数字：明确提示写成字符串
	_, err := Parse([]byte(`{"price_unit":"CNY_PER_1M_TOKENS","models":[{"model_code":"m1","ref_price_in":2}]}`), "")
	if err == nil || !strings.Contains(err.Error(), "字符串") {
		t.Fatalf("number price: %v", err)
	}
	// 拼错字段名不能被静默忽略
	_, err = Parse([]byte(`{"price_unit":"CNY_PER_1M_TOKENS","models":[{"model_code":"m1","ref_price_input":"2"}]}`), "")
	if err == nil || !strings.Contains(err.Error(), "ref_price_input") {
		t.Fatalf("unknown field: %v", err)
	}
	_, err = Parse([]byte(`{"price_unit":"x"} {"price_unit":"y"}`), "")
	if err == nil {
		t.Fatal("two objects should fail")
	}
	// content 与 content_file 二选一；文件读不到报错
	_, err = Parse([]byte(`{"agreements":[{"kind":"seller","version":"1","content":"a","content_file":"x.md"}]}`), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "只能给一个") {
		t.Fatalf("both content: %v", err)
	}
	_, err = Parse([]byte(`{"agreements":[{"kind":"seller","version":"1","content_file":"missing.md"}]}`), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "读不到") {
		t.Fatalf("missing file: %v", err)
	}
}

const goodModel = `{"model_code":"qwen-max","display_name":"通义千问 Max","vendor":"阿里云","origin":"domestic",
	"ref_price_in":"2.4","ref_price_out":"9.6","ref_source":"https://help.aliyun.com/model-studio/models","ref_date":"2026-11-01",
	"count_method":"tokenizer","tokenizer":"qwen"}`

func TestBuildValidation(t *testing.T) {
	ok := mustParse(t, `{"price_unit":"CNY_PER_1M_TOKENS","models":[`+goodModel+`]}`)
	if _, err := Build(ok, Options{}); err != nil {
		t.Fatalf("good model rejected: %v", err)
	}

	cases := []struct {
		name, raw string
		want      []string
	}{
		{"empty", `{"price_unit":"CNY_PER_1M_TOKENS"}`, []string{"导入文件是空的"}},
		{"unit", `{"price_unit":"USD","models":[` + goodModel + `]}`, []string{"price_unit 必须是"}},
		{"unit missing", `{"models":[` + goodModel + `]}`, []string{"price_unit 必须是"}},
		{"required", `{"price_unit":"CNY_PER_1M_TOKENS","models":[{"model_code":"m1","display_name":"M","vendor":"V"}]}`,
			[]string{"origin 必填", "ref_price_in 必填", "ref_price_out 必填", "ref_source 必填", "ref_date 必填", "count_method 必填"}},
		{"micros by mistake", `{"price_unit":"CNY_PER_1M_TOKENS","models":[` + strings.Replace(goodModel, `"ref_price_in":"2.4"`, `"ref_price_in":"2400000"`, 1) + `]}`,
			[]string{"疑似单位写错"}},
		{"bad price", `{"price_unit":"CNY_PER_1M_TOKENS","models":[` + strings.Replace(goodModel, `"ref_price_in":"2.4"`, `"ref_price_in":"2.40001"`, 1) + `]}`,
			[]string{"不是合法的价格"}},
		{"usd without fx", `{"price_unit":"CNY_PER_1M_TOKENS","models":[` + strings.Replace(goodModel, `"origin":"domestic"`, `"origin":"overseas","ref_currency":"USD"`, 1) + `]}`,
			[]string{"折算汇率"}},
		{"tokenizer missing", `{"price_unit":"CNY_PER_1M_TOKENS","models":[` + strings.Replace(goodModel, `,"tokenizer":"qwen"`, ``, 1) + `]}`,
			[]string{"分词器"}},
		{"dup names", `{"price_unit":"CNY_PER_1M_TOKENS","models":[` + goodModel + `,` +
			strings.Replace(strings.Replace(goodModel, `"model_code":"qwen-max"`, `"model_code":"qwen-plus","aliases":["qwen-max"]`, 1), "", "", 1) + `]}`,
			[]string{`名字 "qwen-max"`}},
		{"endpoint", `{"price_unit":"CNY_PER_1M_TOKENS","endpoints":[
			{"vendor":"A","host":"api.a.com","protocol":"openai","api_base":"https://api.b.com/v1"},
			{"vendor":"A","host":"api.c.com","protocol":"grpc","api_base":"https://api.c.com/v1"},
			{"vendor":"A","host":"api.d.com","protocol":"openai","api_base":"https://api.d.com/v1"},
			{"vendor":"A","host":"API.D.COM","protocol":"openai","api_base":"https://api.d.com/v2"}]}`,
			[]string{"主机名必须与 host 一致", "protocol 取 openai", "重复"}},
		{"fee", `{"price_unit":"CNY_PER_1M_TOKENS","platform_fee":{"rate_percent":"2","min_rate_percent":"3"}}`, []string{"不得低于最低服务费率"}},
		{"fee zero", `{"price_unit":"CNY_PER_1M_TOKENS","platform_fee":{"rate_percent":"0","min_rate_percent":"0"}}`, []string{"均须大于 0"}},
		{"fee format", `{"price_unit":"CNY_PER_1M_TOKENS","platform_fee":{"rate_percent":"8%","min_rate_percent":"3"}}`, []string{"不是合法的百分数"}},
		{"fee time", `{"price_unit":"CNY_PER_1M_TOKENS","platform_fee":{"rate_percent":"8","min_rate_percent":"3","effective_from":"2026-12-01"}}`, []string{"RFC 3339"}},
		{"agreements", `{"price_unit":"CNY_PER_1M_TOKENS","agreements":[
			{"kind":"seller","version":"dev-2","content":"正文"},
			{"kind":"seller","version":"2026.11","content":"正文"},
			{"kind":"boss","version":"1","content":"x"},
			{"kind":"privacy","version":"v 1","content":"x"},
			{"kind":"user_service","version":"2026.11","content":"` + ExampleMarker + `正文"}]}`,
			[]string{"dev / example", "同一种协议一次只能导入一个版本", "kind 取", "版本号 1–32 位", "示例文案", "{{clause.tax_reporting}}", "{{clause.ai_content_label}}"}},
		{"disclosures", `{"price_unit":"CNY_PER_1M_TOKENS","disclosures":[
			{"code":"other_notice","version":"1","content":"x"},
			{"code":"relay_privacy","version":"1","content":""}]}`,
			[]string{"未知的披露代码", "content 必填"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Build(mustParse(t, c.raw), Options{})
			msg := problemsOf(t, err)
			for _, w := range c.want {
				if !strings.Contains(msg, w) {
					t.Errorf("want %q in:\n%s", w, msg)
				}
			}
		})
	}
}

func TestPercentPPM(t *testing.T) {
	for in, want := range map[string]int64{"8": 80_000, "7.5": 75_000, "0.0001": 1, "100": 1_000_000, "3.25": 32_500} {
		if got, err := percentPPM(in); err != nil || got != want {
			t.Errorf("%s → %d %v, want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "-1", "8%", "100.0001", "1e2", "8.12345", "1000"} {
		if _, err := percentPPM(bad); err == nil {
			t.Errorf("%q should fail", bad)
		}
	}
}

func TestEffectiveFromParsed(t *testing.T) {
	f := mustParse(t, `{"price_unit":"CNY_PER_1M_TOKENS","disclosures":[{"code":"relay_privacy","version":"2026.11","content":"正式文案","effective_from":"2026-12-01T00:00:00+08:00"}]}`)
	p, err := Build(f, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Disclosures[0].From; got == nil || !got.Equal(time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)) {
		t.Fatalf("from %v", got)
	}
}
