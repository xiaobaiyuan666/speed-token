package datapolicy

import (
	"testing"
)

func sp(s string) *string { return &s }
func ip(v int) *int       { return &v }
func bp(v bool) *bool     { return &v }

func TestParse(t *testing.T) {
	for _, raw := range []string{``, `null`, `{}`, `{"retention":null,"note":"  "}`} {
		if p, err := Parse([]byte(raw)); err != nil || p != nil {
			t.Fatalf("%q → %+v %v", raw, p, err)
		}
	}
	p, err := Parse([]byte(`{"retention":"none","retention_days":30,"training":false,"region":"overseas","policy_url":"https://example.com/p","note":" 说明 "}`))
	if err != nil || p.RetentionDays != nil || *p.Region != RegionOverseas || *p.Note != "说明" || p.Training == nil || *p.Training {
		t.Fatalf("parse %+v %v", p, err)
	}
	for _, bad := range []string{`[]`, `{"x":1}`, `{"retention":"x"}`, `{"retention":"stored","retention_days":3651}`, `{"retention_days":3}`,
		`{"region":"cn"}`, `{"policy_url":"https://u:p@example.com"}`, `{"policy_url":"javascript:alert(1)"}`, `{"training":"no"}`} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Fatalf("%s should fail", bad)
		}
	}
}

func TestWorse(t *testing.T) {
	base := &Policy{Retention: sp(RetentionTemporary), RetentionDays: ip(7), Training: bp(false), Region: sp(RegionDomestic)}
	with := func(f func(p *Policy)) *Policy { c := *base; f(&c); return &c }
	cases := []struct {
		name string
		to   *Policy
		want bool
	}{
		{"same", with(func(p *Policy) {}), false},
		{"clear all", nil, true},
		{"drop region", with(func(p *Policy) { p.Region = nil }), true},
		{"stored", with(func(p *Policy) { p.Retention = sp(RetentionStored) }), true},
		{"none", with(func(p *Policy) { p.Retention, p.RetentionDays = sp(RetentionNone), nil }), false},
		{"longer", with(func(p *Policy) { p.RetentionDays = ip(30) }), true},
		{"shorter", with(func(p *Policy) { p.RetentionDays = ip(3) }), false},
		{"training", with(func(p *Policy) { p.Training = bp(true) }), true},
		{"overseas", with(func(p *Policy) { p.Region = sp(RegionOverseas) }), true},
		{"note only", with(func(p *Policy) { p.Note = sp("x") }), false},
		{"url only", with(func(p *Policy) { p.PolicyURL = sp("https://x.example") }), false},
	}
	for _, c := range cases {
		if got := Worse(base, c.to); got != c.want {
			t.Fatalf("%s: got %v", c.name, got)
		}
	}
	if Worse(nil, base) {
		t.Fatal("declaring from nothing is not worse")
	}
}

func TestEffective(t *testing.T) {
	cur := []byte(`{"retention":"none"}`)
	c, p := Effective(cur, []byte(`{"retention":"stored"}`), false)
	if *c.Retention != RetentionNone || *p.Retention != RetentionStored {
		t.Fatalf("pending %+v %+v", c, p)
	}
	c, p = Effective(cur, []byte(`{"retention":"stored"}`), true)
	if *c.Retention != RetentionStored || p != nil {
		t.Fatalf("passed %+v %+v", c, p)
	}
	c, p = Effective(cur, []byte(`{}`), false)
	if c == nil || p == nil || !p.Empty() {
		t.Fatalf("clear pending %+v %+v", c, p)
	}
	if c, p = Effective(cur, []byte(`{}`), true); c != nil || p != nil {
		t.Fatalf("clear passed %+v %+v", c, p)
	}
	if !Equal(nil, &Policy{}) || Equal(&Policy{Training: bp(false)}, nil) {
		t.Fatal("equal")
	}
}
