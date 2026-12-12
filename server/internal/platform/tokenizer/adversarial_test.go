package tokenizer

import (
	"strings"
	"testing"
	"time"
)

// 「<」密集与 added token 前缀构成的输入（审查发现）：CountStable 不能逐字符递归，nextAdded 不能对每个「<」逐个比对 818 个字面量。
// 要求：CountStable 与 Count 耗时同一数量级；增量数（CountStable + 剩余 Count）与整段一次数相同。
func TestAddedTokenAdversarial(t *testing.T) {
	tk, err := Get(DeepSeekV3)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"lt-64k":       strings.Repeat("<", 64<<10),
		"lt-1m":        strings.Repeat("<", 1<<20),
		"lt-bar-64k":   strings.Repeat("<｜", 16<<10),
		"lt-bar-1m":    strings.Repeat("<｜", 256<<10),
		"partial-tail": strings.Repeat("abc <｜Us", 20000),
		"html-1m":      strings.Repeat("<div class=\"x\"><span>hello world</span> <a href=\"/p?q=1\">link</a></div>\n", 1<<20/70),
	}
	for name, s := range cases {
		t0 := time.Now()
		full, err := tk.Count(s)
		dc := time.Since(t0)
		if err != nil {
			t.Fatal(name, err)
		}
		t0 = time.Now()
		n, cut, err := tk.CountStable(s)
		ds := time.Since(t0)
		if err != nil {
			t.Fatal(name, err)
		}
		rest, _ := tk.Count(s[cut:])
		if n+rest != full {
			t.Errorf("%s: stable %d + rest %d != full %d", name, n, rest, full)
		}
		limit := 3*dc + 50*time.Millisecond
		if ds > limit {
			t.Errorf("%s: CountStable %v vs Count %v", name, ds, dc)
		}
		if dc > 2*time.Second*raceSlowdown {
			t.Errorf("%s: Count %v too slow", name, dc)
		}
		t.Logf("%s (%d KB): Count %v, CountStable %v (n=%d cut=%d)", name, len(s)>>10, dc.Round(time.Millisecond), ds.Round(time.Millisecond), n, cut)
	}
	// 未收全的字面量留到下次，收全后按 1 个 token 数
	s := "hello world, this is a test of streaming " + "<｜User"
	n, cut, _ := tk.CountStable(s)
	if !strings.HasSuffix(s[:cut], " ") && cut > strings.Index(s, "<") {
		t.Fatalf("cut %d inside partial added token", cut)
	}
	rest, _ := tk.Count(s[cut:] + "｜>")
	full, _ := tk.Count(s + "｜>")
	if n+rest != full {
		t.Fatalf("partial added: %d + %d != %d", n, rest, full)
	}
}

// 1MB「<」与类 HTML 文本的计数耗时（报告用）。
func BenchmarkCountLT1M(b *testing.B) {
	s := strings.Repeat("<", 1<<20)
	for _, name := range Names() {
		tk, _ := Get(name)
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(s)))
			for i := 0; i < b.N; i++ {
				_, _ = tk.Count(s)
			}
		})
	}
}
