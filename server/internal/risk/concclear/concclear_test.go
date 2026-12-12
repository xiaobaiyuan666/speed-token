package concclear

import "testing"

func TestPPMAndRule(t *testing.T) {
	if ppmOf(90_000_000, 1_500_000) != 135_000_000 || ppmOf(9_000_000_000_000, 3_000_000) != 27_000_000_000_000 {
		t.Fatal("ppmOf")
	}
	// report/todos_finance.go 写死了同名常量（月度汇总待办按它查 auto_actions）
	if Rule.Name != "concentration.auto_clear" || Rule.Desc == "" || !Rule.Fund {
		t.Fatalf("%+v", Rule)
	}
	if p := LoadParams(t.Context(), nil); p.Days != 35 || p.SinglePPM != 1_500_000 || p.TotalPPM != 3_000_000 {
		t.Fatalf("%+v", p)
	}
}
