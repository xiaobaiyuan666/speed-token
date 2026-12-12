package gateway

import "testing"

func TestBuyerCheckSet(t *testing.T) {
	seen := map[string]bool{}
	for _, q := range buyerCheckSet {
		if q.Ref == "" || q.Prompt == "" || q.Answer == "" || seen[q.Category] {
			t.Fatalf("题目不完整或题型重复：%+v", q)
		}
		seen[q.Category] = true
		if !q.correct(q.Answer) || !q.correct("  `"+q.Answer+"`.\n") || !q.correct("**"+q.Answer+"**") {
			t.Errorf("%s：标准答案及常见包裹形式应判对", q.Ref)
		}
		if q.correct(q.Answer+" because") || q.correct("") || q.correct("The answer is "+q.Answer) {
			t.Errorf("%s：多余文字、空回复不应判对", q.Ref)
		}
	}
	for i := 0; i < 20; i++ {
		got := pickBuyerCheck(buyerCheckPerRun)
		if len(got) != buyerCheckPerRun {
			t.Fatalf("len = %d", len(got))
		}
		cats := map[string]bool{}
		for _, q := range got {
			if cats[q.Category] {
				t.Fatalf("同一次里题型重复：%+v", got)
			}
			cats[q.Category] = true
		}
	}
	if len(pickBuyerCheck(99)) != len(buyerCheckSet) {
		t.Fatal("取的题数不超过题集大小")
	}
}
