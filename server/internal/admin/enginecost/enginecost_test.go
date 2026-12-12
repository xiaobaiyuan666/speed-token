package enginecost

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/admin/initimport"
)

// 测试目录中的 16 个模型与别名。
var prodTaken = map[string]string{
	"deepseek-flash": "deepseek-flash", "deepseek-chat": "deepseek-flash", "deepseek-v4-flash": "deepseek-flash", "deepseek-v4-pro": "deepseek-v4-pro",
	"qwen-max": "qwen-max", "glm-4-plus": "glm-4-plus", "claude-fable-5-2": "claude-fable-5-2", "claude-sonnet-4-6": "claude-sonnet-4-6",
	"gpt-6.1-sol": "gpt-6.1-sol", "claude-sonnet-5-5": "claude-sonnet-5-5", "gpt-6.1-terra": "gpt-6.1-terra", "gpt-6.2-astra": "gpt-6.2-astra",
	"gpt-6.2-sol": "gpt-6.2-sol", "claude-opus-4-8": "claude-opus-4-8", "claude-haiku-5-5": "claude-haiku-5-5", "gpt-5.6-luna": "gpt-5.6-luna",
	"gpt-6-astra": "gpt-6-astra", "claude-opus-5-5": "claude-opus-5-5",
}

// Go 规则与内置目录样例一致（模型集合、别名、价格、上下文、能力、计数方式逐项相同）。
func TestBuildMatchesFirstImport(t *testing.T) {
	tb, err := Table()
	if err != nil {
		t.Fatal(err)
	}
	res := Build(tb, prodTaken, time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC))
	raw, err := os.ReadFile("../../../../deploy/prod/init-import.catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	var f initimport.File
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(res.Fresh) != len(f.Models) {
		t.Fatalf("fresh %d, file %d", len(res.Fresh), len(f.Models))
	}
	norm := func(m initimport.ModelIn) initimport.ModelIn {
		m.Comment = nil
		return m
	}
	for i, c := range res.Fresh {
		got, want := norm(c.Model), norm(f.Models[i])
		if !reflect.DeepEqual(got, want) {
			gb, _ := json.Marshal(got)
			wb, _ := json.Marshal(want)
			t.Fatalf("models[%d]:\n go  %s\n py  %s", i, gb, wb)
		}
	}
	if len(res.AliasAdds) != 6 || !reflect.DeepEqual(res.AliasAdds["claude-opus-4-8"], []string{"claude-opus-4.8"}) {
		t.Fatalf("alias adds %v", res.AliasAdds)
	}
	if _, ok := res.Known["gpt-6.1-sol"]; !ok {
		t.Fatal("gpt-6.1-sol should be matched as known")
	}
}

// 内置价格表与生产引擎镜像同一版本。
func TestEngineVersionMatchesCompose(t *testing.T) {
	b, err := os.ReadFile("../../../../deploy/docker-compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "litellm-database:v"+EngineVersion+"@") {
		t.Fatalf("compose litellm image is not v%s：升级引擎时同步重新生成 data/ 下的价格表", EngineVersion)
	}
}
