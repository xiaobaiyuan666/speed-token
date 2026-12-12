package risk

import "testing"

// 附加提示词变大的风控事件有中文类型名。
func TestSummaryOfOverheadIncreased(t *testing.T) {
	if got := summaryOf("overhead_increased"); got != "附加提示词用量异常增长" {
		t.Fatalf("summary %q", got)
	}
}
