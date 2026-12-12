package initimport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// catalogPath 是模型目录内置的导入文件（从引擎价格表生成）。
const catalogPath = "../../../../deploy/prod/init-import.catalog.json"

// 生成的文件要能被导入校验通过；名字（模型名 + 别名）不重复；每个模型都有成本基准价与来源；Claude 有点号别名。
func TestCatalogImportFile(t *testing.T) {
	raw, err := os.ReadFile(catalogPath)
	if err != nil {
		t.Fatal(err)
	}
	f, err := Parse(raw, filepath.Dir(catalogPath))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if f.Example {
		t.Fatal("目录文件不能标 example（要导入生产）")
	}
	p, err := Build(f, Options{})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if len(p.Models) < 100 {
		t.Fatalf("只收了 %d 个模型", len(p.Models))
	}
	for _, in := range f.Models {
		if in.CostBasisUSDIn == nil || in.CostBasisUSDOut == nil || in.CostBasisSource == "" || !strings.Contains(in.RefSource, "LiteLLM") {
			t.Errorf("%s：成本基准价或来源缺", in.ModelCode)
		}
		if strings.Contains(in.ModelCode, "/") || strings.HasPrefix(in.ModelCode, "ft:") {
			t.Errorf("%s：模型代码不应带厂商前缀或是微调", in.ModelCode)
		}
	}
	names := map[string]bool{}
	for _, m := range p.Models {
		names[m.Code] = true
		for _, a := range m.Aliases {
			names[a] = true
		}
	}
	for _, want := range []string{"claude-sonnet-4-5", "claude-sonnet-4.5-20250929", "claude-opus-4-7", "gpt-5.6-sol", "glm-5", "qwen3-max", "kimi-k3"} {
		if !names[want] {
			t.Errorf("目录里应有 %q", want)
		}
	}
}
