package tokenizer

import (
	"runtime"
	"testing"
	"time"
)

// TestLoadCost 记下每个分词器的加载耗时与常驻内存（报告用；只在 -v 时看日志）。
func TestLoadCost(t *testing.T) {
	for _, x := range infos {
		runtime.GC()
		var a, b runtime.MemStats
		runtime.ReadMemStats(&a)
		start := time.Now()
		tk, err := load(x)
		d := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		runtime.GC()
		runtime.ReadMemStats(&b)
		t.Logf("%s: load %v, heap +%.1f MB", x.Name, d.Round(time.Millisecond), float64(int64(b.HeapAlloc)-int64(a.HeapAlloc))/1e6)
		runtime.KeepAlive(tk)
	}
}
