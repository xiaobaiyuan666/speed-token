package initimport

import (
	"strings"
	"testing"
)

// ModelIn 的成本基准价（美元 / 百万 token 字符串，与价格同精度）；填了任一项时来源、日期必填。
func TestCostBasisFields(t *testing.T) {
	with := func(extra string) string {
		return `{"price_unit":"CNY_PER_1M_TOKENS","models":[` + strings.Replace(goodModel, `"model_code":"qwen-max"`, `"model_code":"qwen-max",`+extra, 1) + `]}`
	}
	p, err := Build(mustParse(t, with(`"cost_basis_usd_in":"0.3","cost_basis_usd_out":"1.25","cost_basis_source":"官网价格页","cost_basis_date":"2026-11-20"`)), Options{})
	if err != nil {
		t.Fatalf("good basis rejected: %v", err)
	}
	m := p.Models[0]
	if m.CostBasisUSDIn == nil || *m.CostBasisUSDIn != 300_000 || *m.CostBasisUSDOut != 1_250_000 || m.CostBasisUSDCacheRead != nil ||
		m.CostBasisSource == nil || m.CostBasisDate == nil || m.CostBasisDate.Format("2006-01-02") != "2026-11-20" {
		t.Fatalf("basis %+v", m.Model)
	}
	// 未填基准价：照常通过，各项为空
	p, err = Build(mustParse(t, with(`"display_name":"Qwen Max"`)), Options{})
	if err == nil && p.Models[0].CostBasisUSDIn != nil {
		t.Fatal("no basis expected")
	}
	for name, c := range map[string]struct{ extra, want string }{
		"no source": {`"cost_basis_usd_in":"0.3","cost_basis_date":"2026-11-20"`, "cost_basis_source 必填"},
		"no date":   {`"cost_basis_usd_in":"0.3","cost_basis_source":"官网"`, "cost_basis_date 必填"},
		"bad date":  {`"cost_basis_usd_in":"0.3","cost_basis_source":"官网","cost_basis_date":"20261120"`, "cost_basis_date 格式"},
		"precision": {`"cost_basis_usd_in":"0.30001","cost_basis_source":"官网","cost_basis_date":"2026-11-20"`, "cost_basis_usd_in"},
		"negative":  {`"cost_basis_usd_out":"-1","cost_basis_source":"官网","cost_basis_date":"2026-11-20"`, "cost_basis_usd_out"},
		"example":   {`"cost_basis_usd_in":"0.3","cost_basis_source":"示例来源","cost_basis_date":"2026-11-20"`, "cost_basis_source 还是示例数据"},
	} {
		_, err := Build(mustParse(t, with(c.extra)), Options{})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
