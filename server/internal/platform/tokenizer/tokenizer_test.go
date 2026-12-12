package tokenizer

import (
	"encoding/json"
	"math/rand"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

type goldenRow struct {
	Text  string `json:"text"`
	O200k int    `json:"o200k_base"`
	CL100 int    `json:"cl100k_base"`
	DS    int    `json:"deepseek_v3"`
}

func golden(t testing.TB) []goldenRow {
	t.Helper()
	b, err := os.ReadFile("testdata/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g struct {
		Rows []goldenRow `json:"rows"`
	}
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	if len(g.Rows) < 400 {
		t.Fatalf("golden rows %d", len(g.Rows))
	}
	return g.Rows
}

func want(r goldenRow, name string) int {
	switch name {
	case O200kBase:
		return r.O200k
	case CL100kBase:
		return r.CL100
	}
	return r.DS
}

// 与官方实现（tiktoken 0.14.0、tokenizers 0.23.3）逐条相等。
func TestGolden(t *testing.T) {
	rows := golden(t)
	for _, name := range Names() {
		tk, err := Get(name)
		if err != nil {
			t.Fatal(err)
		}
		bad := 0
		for _, r := range rows {
			got, err := tk.Count(r.Text)
			if err != nil {
				t.Fatalf("%s %q: %v", name, r.Text, err)
			}
			if got != want(r, name) {
				bad++
				if bad <= 5 {
					t.Errorf("%s %q: got %d want %d", name, clip(r.Text), got, want(r, name))
				}
			}
		}
		if bad > 0 {
			t.Errorf("%s: %d/%d mismatches", name, bad, len(rows))
		}
	}
}

func clip(s string) string {
	if utf8.RuneCountInString(s) > 60 {
		return string([]rune(s)[:60]) + "…"
	}
	return s
}

// 流式：任意切成小片，用 CountStable 增量数，结果与整段一次数相同。
func TestCountStableChunks(t *testing.T) {
	rows := golden(t)
	rng := rand.New(rand.NewSource(1))
	for _, name := range Names() {
		tk, _ := Get(name)
		for i, r := range rows {
			if i%3 != 0 {
				continue
			}
			rs := []rune(r.Text)
			total, buf := 0, ""
			for p := 0; p < len(rs); {
				k := min(len(rs)-p, 1+rng.Intn(7))
				buf += string(rs[p : p+k])
				p += k
				n, cut, err := tk.CountStable(buf)
				if err != nil {
					t.Fatal(err)
				}
				total += n
				buf = buf[cut:]
			}
			n, _ := tk.Count(buf)
			total += n
			if total != want(r, name) {
				t.Errorf("%s chunked %q: got %d want %d", name, clip(r.Text), total, want(r, name))
			}
		}
	}
}

func TestInfoAndErrors(t *testing.T) {
	if _, err := Get("nope"); err == nil {
		t.Fatal("unknown tokenizer must fail")
	}
	if len(Names()) != 3 || Names()[0] != O200kBase {
		t.Fatalf("names %v", Names())
	}
	for _, x := range Infos() {
		if x.Source == "" || x.License == "" || len(x.SHA256) != 64 || x.Default <= 0 {
			t.Fatalf("info %+v", x)
		}
	}
	bad := Info{Name: "x", File: infos[0].File, SHA256: strings.Repeat("0", 64), Format: "tiktoken"}
	if _, err := load(bad); err == nil || !strings.Contains(err.Error(), "SHA256") {
		t.Fatalf("sha mismatch must fail: %v", err)
	}
}

// 超长无空格输入不能拖成平方复杂度（网关数的是不可信输入）。
func TestLongPieceLinearish(t *testing.T) {
	for _, name := range Names() {
		tk, _ := Get(name)
		s := strings.Repeat("ab", 100_000) // 20 万字节的单段
		start := time.Now()
		n, err := tk.Count(s)
		if err != nil || n == 0 {
			t.Fatalf("%s: %d %v", name, n, err)
		}
		if d := time.Since(start); d > 3*time.Second*raceSlowdown {
			t.Fatalf("%s: 200KB single piece took %v", name, d)
		}
	}
}

func TestConcurrent(t *testing.T) {
	rows := golden(t)
	tk, _ := Get(DeepSeekV3)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, r := range rows[:100] {
				if n, _ := tk.Count(r.Text); n != r.DS {
					t.Errorf("concurrent mismatch %q", clip(r.Text))
					return
				}
			}
		}()
	}
	wg.Wait()
}

func benchText() (zh, en string) {
	var b strings.Builder
	b.WriteString("以下是一份仓库巡检记录。\n")
	for i := 1; i < 400; i++ {
		b.WriteString("第")
		b.WriteString(strings.Repeat("7", 1+i%3))
		b.WriteString("号货架：纸箱完好，温度 18 度，湿度 45%，无异常。\n")
	}
	zh = b.String()
	en = strings.Repeat("Engineers measured the bridge vibration at dawn, noon and dusk to compare thermal expansion effects. ", 600)
	return
}

// BenchmarkCount10k：约 1 万 token 的输入（中文巡检记录、英文段落）。
func BenchmarkCount10k(b *testing.B) {
	zh, en := benchText()
	for _, name := range Names() {
		tk, _ := Get(name)
		for _, c := range []struct{ n, s string }{{"zh", zh}, {"en", en}} {
			n, _ := tk.Count(c.s)
			b.Run(name+"/"+c.n, func(b *testing.B) {
				b.SetBytes(int64(len(c.s)))
				b.ReportMetric(float64(n), "tokens")
				for i := 0; i < b.N; i++ {
					_, _ = tk.Count(c.s)
				}
			})
		}
	}
}

func BenchmarkCountShort(b *testing.B) {
	s := "请帮我把下面这段 SQL 改成支持分页的版本：SELECT id, name FROM users WHERE status = 'active' ORDER BY id; 每页 20 条。"
	for _, name := range Names() {
		tk, _ := Get(name)
		b.Run(name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				_, _ = tk.Count(s)
			}
		})
	}
}
