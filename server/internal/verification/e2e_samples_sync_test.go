package verification

import (
	"os"
	"regexp"
	"strconv"
	"testing"

	"speedtoken/server/internal/platform/enum"
)

// verify/e2e.py 的 _TK 是内置分词与计量样本的副本（e2e 基线按它算假上游计数，真实中转站 Retest 按它补采）。两边必须逐字相同。
func TestE2ESamplesInSyncWithBuiltin(t *testing.T) {
	b, err := os.ReadFile("../../../verify/e2e.py")
	if err != nil {
		t.Skip("verify/e2e.py not found")
	}
	re := regexp.MustCompile(`(?m)^    "(tk-[a-z0-9-]+)": (".*"),$`)
	got := map[string]string{}
	for _, m := range re.FindAllStringSubmatch(string(b), -1) {
		s, err := strconv.Unquote(m[2])
		if err != nil {
			t.Fatalf("%s: %v", m[1], err)
		}
		got[m[1]] = s
	}
	for _, q := range builtin[enum.QuestionTokenizer] {
		if got[q.Ref] != q.Prompt {
			t.Errorf("%s differs:\n go: %q\n py: %q", q.Ref, q.Prompt, got[q.Ref])
		}
	}
}
