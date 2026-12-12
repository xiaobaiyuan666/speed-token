package keyword

import (
	"context"
	"slices"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/moderation"
)

func TestNormalize(t *testing.T) {
	for in, want := range map[string]string{
		"ＳＴ-moderation_ ＨＩＴ": "stmoderationhit", // 全角、大小写、分隔符
		"测★试 词":              "测试词",             // 其他符号与空白
		"敏　感\t词\n":           "敏感词",             // 全角空格、制表、换行
		"违​禁":                "违禁",              // 零宽空格
		"①②③":                "123",             // 兼容字符
		"「测试」、。！":            "测试",              // 中文标点
		"¥100":               "¥100",            // 货币符号保留
		"Ａ+Ｂ=Ｃ":              "abc",             // 数学符号去掉
	} {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", in, got, want)
		}
		if Normalize(Normalize(in)) != Normalize(in) {
			t.Errorf("Normalize 不幂等：%q", in)
		}
	}
}

func TestMatch(t *testing.T) {
	m := Build([]Word{
		{Text: "违禁品", Category: CatContraband}, {Text: "禁品", Category: CatOther}, // 互相包含
		{Text: "he", Category: CatOther}, {Text: "she", Category: CatPorn}, {Text: "hers", Category: CatFraud}, // 经典重叠
		{Text: "ST-MODERATION-HIT", Category: CatContraband},
		{Text: "违禁品", Category: CatFraud}, // 重复：留第一个
		{Text: " - ", Category: CatOther}, // 规范化后为空：跳过
	})
	if m.Len() != 6 || m.MaxWordRunes() != len("stmoderationhit") {
		t.Fatalf("len %d max %d", m.Len(), m.MaxWordRunes())
	}
	text := "买点违 禁品吧"
	hits := m.Match(text)
	if len(hits) != 2 || hits[0].Word != "违禁品" || hits[0].Category != CatContraband || hits[1].Word != "禁品" {
		t.Fatalf("%+v", hits)
	}
	if got := text[hits[0].Start:hits[0].End]; got != "违 禁品" {
		t.Fatalf("区间 %q", got)
	}
	hits = m.Match("USHERS")
	var words []string
	for _, h := range hits {
		words = append(words, h.Word)
	}
	if !slices.Equal(words, []string{"she", "he", "hers"}) {
		t.Fatalf("%v", words)
	}
	// 全角、分隔符变形也命中；区间覆盖原文
	text = "前缀 ｓｔ·moderation－ｈｉｔ 后缀"
	hits = m.Match(text)
	if len(hits) != 1 || text[hits[0].Start:hits[0].End] != "ｓｔ·moderation－ｈｉｔ" {
		t.Fatalf("%+v", hits)
	}
	if v := VerdictOf(m.Match("hers 违禁品")); !v.Hit || v.Suggestion != moderation.SuggestBlock || !slices.Equal(v.Labels, []string{CatContraband, CatFraud, CatOther}) {
		t.Fatalf("%+v", v)
	}
	if v := VerdictOf(m.Match("正常内容")); v.Hit || v.Suggestion != moderation.SuggestPass {
		t.Fatalf("%+v", v)
	}
	var nilM *Matcher
	if nilM.Match("违禁品") != nil || nilM.MaxWordRunes() != 0 || nilM.NewStream().Feed("违禁品") != nil {
		t.Fatal("nil Matcher 应等于空词表")
	}
}

func TestStreamAcrossDeltas(t *testing.T) {
	m := Build([]Word{{Text: "违禁品", Category: CatContraband}, {Text: "ST-MODERATION-HIT", Category: CatContraband}})
	s := m.NewStream()
	deltas := []string{"你好，ST", "-MODER", "ATION", "-H", "IT 后面"}
	var got []StreamHit
	var at int
	for i, d := range deltas {
		if h := s.Feed(d); h != nil {
			got, at = h, i
		}
	}
	if len(got) != 1 || at != 4 {
		t.Fatalf("应在第 5 个增量完成命中：%+v at %d", got, at)
	}
	all := strings.Join(deltas, "")
	if all[got[0].Start:got[0].End] != "ST-MODERATION-HIT" || got[0].DeltaStart != -len("ST-MODERATION-H") || got[0].DeltaEnd != 2 {
		t.Fatalf("%+v", got[0])
	}
	// 整个词在一个增量里：DeltaStart 指向词开头，前面的部分可以安全写出
	s = m.NewStream()
	s.Feed("前文")
	h := s.Feed("ab违 禁品cd")
	if len(h) != 1 || h[0].DeltaStart != 2 || "ab违 禁品cd"[:h[0].DeltaStart] != "ab" {
		t.Fatalf("%+v", h)
	}
	// Held：末尾可能是词开头的部分
	s = m.NewStream()
	s.Feed("普通文字")
	if s.Held() != 0 {
		t.Fatal(s.Held())
	}
	s.Feed("然后违 ")
	if s.Held() != len("违 ") {
		t.Fatalf("held %d", s.Held())
	}
	s.Feed("规")
	if s.Held() != 0 {
		t.Fatalf("凑不成词后应为 0：%d", s.Held())
	}
	// 窗口很长的流：只保留最近的字符，跨很多增量仍能命中
	s = m.NewStream()
	for range 1000 {
		s.Feed("无关内容")
	}
	if h := s.Feed("违"); h != nil {
		t.Fatal(h)
	}
	if h := s.Feed("禁品"); len(h) != 1 || h[0].DeltaStart != -len("违") || len(s.win) > 2*s.maxWin {
		t.Fatalf("%+v win %d", h, len(s.win))
	}
}

func TestParseLines(t *testing.T) {
	words, bad := ParseLines("# 注释\n词一\n词二,porn\n词三\t违禁违法\n\n词四,未知分类\n - \n", CatOther)
	if len(words) != 3 || words[0].Category != CatOther || words[1].Category != CatPorn || words[2].Category != CatContraband {
		t.Fatalf("%+v", words)
	}
	if !slices.Equal(bad, []int{6, 7}) {
		t.Fatalf("%v", bad)
	}
}

func TestStaticChecker(t *testing.T) {
	c := NewStatic(Word{Text: moderation.MarkerHit, Category: CatContraband})
	if c.Name() != "keyword" {
		t.Fatal(c.Name())
	}
	v, err := c.Check(context.Background(), moderation.Req{Direction: moderation.DirInput, Text: strings.Repeat("长", 5000) + moderation.MarkerHit})
	if err != nil || !v.Hit || !slices.Equal(v.Labels, []string{CatContraband}) {
		t.Fatalf("%+v %v", v, err)
	}
	if v, _ := c.Check(context.Background(), moderation.Req{Text: moderation.MarkerGuardHit}); v.Hit {
		t.Fatal("护栏专用特征串不在词库里")
	}
	var nc *Checker
	if v, err := nc.Check(context.Background(), moderation.Req{Text: moderation.MarkerHit}); err != nil || v.Hit {
		t.Fatal("nil Checker 不命中")
	}
}
