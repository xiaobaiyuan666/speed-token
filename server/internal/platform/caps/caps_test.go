package caps

import "testing"

func ip(v int) *int      { return &v }
func i64(v int64) *int64 { return &v }
func bp(v bool) *bool    { return &v }

// 声明与核实的状态转换。
func TestTransitions(t *testing.T) {
	cases := []struct {
		cur  int16
		decl bool
		want int16
	}{
		{None, true, Declared}, {None, false, None}, {Declared, false, None}, {Declared, true, Declared},
		{Supported, false, Supported}, {Supported, true, Supported}, {Unsupported, true, Unsupported}, {Unsupported, false, Unsupported},
	}
	for _, c := range cases {
		if got := OnDeclare(c.cur, c.decl); got != c.want {
			t.Fatalf("OnDeclare(%d,%v)=%d want %d", c.cur, c.decl, got, c.want)
		}
	}
	if OnVerify(Declared, nil) != Declared || OnVerify(None, bp(true)) != Supported || OnVerify(Supported, bp(false)) != Unsupported {
		t.Fatal("OnVerify")
	}
	if Code(Supported) != "supported" || Code(9) != "none" {
		t.Fatal("Code")
	}
}

func TestValidate(t *testing.T) {
	cat := 128000
	ok := []Decl{{}, {Tools: true, ContextLen: ip(128000), MaxOutput: ip(8192), TTFTP50MS: ip(800)}}
	for _, d := range ok {
		if err := d.Validate(&cat, false); err != nil {
			t.Fatalf("%+v: %v", d, err)
		}
	}
	bad := []Decl{{ContextLen: ip(0)}, {ContextLen: ip(200000)}, {MaxOutput: ip(9000), ContextLen: ip(8000)}, {TTFTP50MS: ip(0)}, {MaxOutput: ip(MaxMaxOutput + 1)}}
	for _, d := range bad {
		if d.Validate(&cat, false) == nil {
			t.Fatalf("%+v should fail", d)
		}
	}
	if (Decl{Tools: true}).Validate(nil, true) == nil || (Decl{ContextLen: ip(8192)}).Validate(nil, true) != nil {
		t.Fatal("embed rules")
	}
}

func TestTTFTPromise(t *testing.T) {
	if p := TTFTPromise(i64(800), i64(700)); p.Status != "met" {
		t.Fatal(p)
	}
	if p := TTFTPromise(i64(800), i64(900)); p.Status != "missed" {
		t.Fatal(p)
	}
	if p := TTFTPromise(nil, i64(900)); p.Status != "unknown" {
		t.Fatal(p)
	}
}
