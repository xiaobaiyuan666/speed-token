package verification

import "testing"

// 题集自洽——每道题的标准答案能通过自己的判定；啰嗦的回答不算对
func TestCapProbeSet(t *testing.T) {
	plain := map[string]string{
		"cap-follow-1": "cobalt-cobalt-cobalt", "cap-follow-2": `{"a":7,"b":"x"}`, "cap-follow-3": "10,9,8,7,6,5,4,3,2,1",
	}
	seen := map[string]bool{}
	cats := map[string]int{}
	for _, q := range capProbeSet {
		if seen[q.Ref] {
			t.Fatalf("重复的 ref %s", q.Ref)
		}
		seen[q.Ref] = true
		cats[q.Category]++
		ans := q.Answer
		if q.Raw {
			ans = plain[q.Ref]
		}
		if ans == "" || !q.correct(ans) {
			t.Errorf("%s：标准答案 %q 没通过判定", q.Ref, ans)
		}
		if !q.correct("  " + ans + "\n") {
			t.Errorf("%s：首尾空白应容许", q.Ref)
		}
		if q.correct("The answer is " + ans + " because of reasons") {
			t.Errorf("%s：夹带说明不应算对", q.Ref)
		}
		if q.correct("") {
			t.Errorf("%s：空回答不应算对", q.Ref)
		}
	}
	if len(cats) != 6 {
		t.Fatalf("应有 6 类，得到 %v", cats)
	}
	for c, n := range cats {
		if n != 4 {
			t.Errorf("%s 类应有 4 道，得到 %d", c, n)
		}
	}
	q := capProbeSet[0] // 1825394
	for _, s := range []string{"1825394.", `"1825394"`, "**1825394**"} {
		if !q.correct(s) {
			t.Errorf("首尾标点应容许：%q", s)
		}
	}
	for _, s := range []string{"1,825,394", "18253940", "1825394 or so"} {
		if q.correct(s) {
			t.Errorf("不应算对：%q", s)
		}
	}
	if capProbeSet[4].Ref != "cap-logic-1" || !capProbeSet[4].correct("carol") {
		t.Error("不分大小写")
	}
}

func TestPickCapQuestions(t *testing.T) {
	for i := 0; i < 50; i++ {
		got := pickCapQuestions(capProbePerRun)
		if len(got) != capProbePerRun {
			t.Fatalf("len %d", len(got))
		}
		cats, refs := map[string]bool{}, map[string]bool{}
		for _, q := range got {
			cats[q.Category], refs[q.Ref] = true, true
		}
		if len(cats) != 6 || len(refs) != capProbePerRun {
			t.Fatalf("6 道应各取一类且不重复：%v", got)
		}
	}
	if n := len(pickCapQuestions(100)); n != len(capProbeSet) {
		t.Fatalf("超过题数时取全部：%d", n)
	}
}

// ⑥：输出额度用完时放宽上限重试的判定
func TestNeedRoomyRetry(t *testing.T) {
	empty := func(x ProbeResult) bool { return emptyReply(x) }
	cases := []struct {
		name string
		res  ProbeResult
		mt   int
		want bool
	}{
		{"思考占满额度、正文为空（OpenAI）", ProbeResult{OK: true, FinishReason: "length"}, 16, true},
		{"思考占满额度、正文为空（Anthropic）", ProbeResult{OK: true, FinishReason: "max_tokens"}, 16, true},
		{"Responses 未完成", ProbeResult{OK: true, FinishReason: "incomplete"}, 16, true},
		{"额度用完但已有正文", ProbeResult{OK: true, FinishReason: "length", Text: "OK"}, 16, false},
		{"额度用完但有工具调用", ProbeResult{OK: true, FinishReason: "length", ToolCalls: 1}, 16, false},
		{"正常结束的空回复仍算响应不符", ProbeResult{OK: true, FinishReason: "stop"}, 16, false},
		{"调用失败不重试", ProbeResult{OK: false, FinishReason: "length"}, 16, false},
		{"上限已经够大不再重试", ProbeResult{OK: true, FinishReason: "length"}, roomyMaxTokens, false},
	}
	for _, c := range cases {
		if got := needRoomyRetry(c.res, c.mt, empty); got != c.want {
			t.Errorf("%s：got %v", c.name, got)
		}
	}
	if capProbeMaxTokens != roomyMaxTokens || roomyMaxTokens < 512 {
		t.Fatal("短答案检测的输出上限应统一为 roomyMaxTokens")
	}
}
