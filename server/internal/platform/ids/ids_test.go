package ids

import (
	"sort"
	"strings"
	"testing"
	"time"
)

func TestMonotonicAndUnique(t *testing.T) {
	g := NewGenerator(7)
	seen := map[int64]bool{}
	prev := int64(0)
	for i := 0; i < 20000; i++ { // 跨越多个毫秒，也会用满单毫秒的 4096 个序号
		id := g.Next()
		if id <= prev {
			t.Fatalf("not monotonic: %d after %d", id, prev)
		}
		if seen[id] {
			t.Fatalf("dup %d", id)
		}
		seen[id] = true
		prev = id
	}
}

func TestClockBackwards(t *testing.T) {
	g := NewGenerator(1)
	now := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)
	g.now = func() time.Time { return now }
	a := g.Next()
	now = now.Add(-time.Second)
	b := g.Next()
	if b <= a {
		t.Fatalf("clock backwards broke monotonicity")
	}
}

func TestEncodeRoundTripAndOrder(t *testing.T) {
	var list []string
	var raw []int64
	for i := 0; i < 1000; i++ {
		id := New()
		s := Format(Listing, id)
		if !strings.HasPrefix(s, "lst_") || len(s) != 17 {
			t.Fatalf("bad format %s", s)
		}
		back, err := Parse(Listing, s)
		if err != nil || back != id {
			t.Fatalf("roundtrip %s: %v %d != %d", s, err, back, id)
		}
		list = append(list, s)
		raw = append(raw, id)
	}
	if !sort.StringsAreSorted(list) {
		t.Fatal("string form not time ordered")
	}
	if _, err := Parse(User, list[0]); err == nil {
		t.Fatal("wrong prefix accepted")
	}
	if _, err := Decode("zzzzzzzzzzzzz"); err == nil {
		t.Fatal("overflow accepted")
	}
	if ts := Time(raw[0]); time.Since(ts) > time.Minute || time.Until(ts) > time.Minute {
		t.Fatalf("time extraction off: %v", ts)
	}
}

func TestShortCodeAndNo(t *testing.T) {
	for i := 0; i < 100; i++ {
		c := ShortCode()
		if len(c) != 6 || strings.ToLower(c) != c {
			t.Fatalf("bad short code %q", c)
		}
	}
	no := NewNo("RC")
	if len(no) != 2+8+13 || strings.ToUpper(no) != no {
		t.Fatalf("bad no %q", no)
	}
	if len(RandomToken(32)) != 52 {
		t.Fatalf("token len %d", len(RandomToken(32)))
	}
}
