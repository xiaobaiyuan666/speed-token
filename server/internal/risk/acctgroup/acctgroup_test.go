package acctgroup

import (
	"reflect"
	"testing"
	"time"
)

func u(id int64) Node { return Node{NodeUser, id} }
func s(id int64) Node { return Node{NodeStaff, id} }

func ks(keys ...string) map[string]bool {
	m := map[string]bool{}
	for _, k := range keys {
		m[k] = true
	}
	return m
}

func TestComponents(t *testing.T) {
	keys := map[Node]map[string]bool{
		u(1):  ks("device:d1", "user:1"),
		u(2):  ks("device:d1", "account:a1", "user:2"),
		u(3):  ks("account:a1", "user:3"),      // 经 2 的收款账户连到 1
		u(4):  ks("device:d9", "user:4"),       // 单独
		u(5):  ks("phone:p5", "user:5"),        // 与员工 9 同手机号
		s(9):  ks("phone:p5"),                  //
		u(6):  ks("user:6"),                    // 员工 8 绑定的本人账号
		s(8):  ks("user:6", "identity:i8"),     //
		u(7):  ks("identity:i8", "uscc:c7"),    // 员工 8 的身份证 = 7 的法定代表人
		u(10): ks("uscc:shared", "device:pub"), // 公共设备被忽略后与 11 不再相连
		u(11): ks("device:pub"),
	}
	got := Components(keys, map[string]bool{"device:pub": true})
	want := [][]Node{{u(1), u(2), u(3)}, {u(6), u(7), s(8)}, {u(5), s(9)}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("components %v", got)
	}
	// 不忽略时 10、11 成组
	if got := Components(keys, nil); len(got) != 4 {
		t.Fatalf("without exclusion %v", got)
	}
}

func TestAssignGroups(t *testing.T) {
	comps := [][]Node{{u(1), u(2), u(3)}, {u(4), u(5)}, {u(6), u(7)}}
	// 1、2 原在 100，3 原在 200；4 原在 100（被拆走），5 原在 200；6、7 没有组
	cur := map[Node]int64{u(1): 100, u(2): 100, u(3): 200, u(4): 100, u(5): 200}
	got := AssignGroups(comps, cur)
	// 第一组沿用 100（多数）；第二组 100 已被用，改用 200；第三组新建
	if !reflect.DeepEqual(got, []int64{100, 200, 0}) {
		t.Fatalf("assign %v", got)
	}
	// 并列取小的
	if got := AssignGroups([][]Node{{u(1), u(2)}}, map[Node]int64{u(1): 300, u(2): 200}); got[0] != 200 {
		t.Fatalf("tie %v", got)
	}
}

func TestScore(t *testing.T) {
	cases := []struct {
		cats  []string
		score int
	}{
		{[]string{WeakIP}, 40},
		{[]string{WeakIP, WeakSubnet}, 40}, // 同 IP 与同网段不叠加
		{[]string{WeakIP, WeakUA}, 60},     // 达到阈值
		{[]string{WeakSubnet, WeakUA}, 45},
		{[]string{WeakSubnet, WeakInvite}, 55},
		{[]string{WeakSubnet, WeakInvite, WeakUA}, 75},
		{[]string{WeakUA}, 20},
		{[]string{WeakIP, WeakInvite}, 70},
	}
	for _, c := range cases {
		n, ev := Score(ks(c.cats...))
		if n != c.score {
			t.Fatalf("%v → %d want %d (%v)", c.cats, n, c.score, ev)
		}
	}
	_, ev := Score(ks(WeakUA, WeakIP, WeakInvite))
	if ev[0].Signal != WeakIP || ev[1].Signal != WeakInvite || ev[2].Signal != WeakUA {
		t.Fatalf("order %v", ev)
	}
}

func TestKeyRefStable(t *testing.T) {
	if KeyRef("device:abc") != KeyRef("device:abc") || KeyRef("device:abc") == KeyRef("device:abd") || len(KeyRef("x")) != 12 {
		t.Fatal("keyref")
	}
	if Category("account:xyz") != CatAccount {
		t.Fatal("category")
	}
}

// ip_window 只跟着同 IP / 同网段加分；reg_close 只在已有其他弱信号时加分。
func TestScoreA390(t *testing.T) {
	cases := []struct {
		cats  []string
		score int
	}{
		{[]string{WeakWindow}, 0},                                    // 没有同一网络，不加
		{[]string{WeakRegClose}, 0},                                  // 单独出现不计分
		{[]string{WeakUA, WeakRegClose}, 30},                         // 跟着其他信号才加
		{[]string{WeakIP, WeakWindow}, 50},                           // 同 IP + 24 小时内先后首次出现
		{[]string{WeakIP, WeakWindow, WeakRegClose}, 60},             // 批量注册：达到阈值
		{[]string{WeakSubnet, WeakUA}, 45},                           // 办公室常见情况仍不报
		{[]string{WeakSubnet, WeakUA, WeakWindow}, 55},               // 只是同一天出现，仍不报
		{[]string{WeakSubnet, WeakUA, WeakWindow, WeakRegClose}, 65}, // 再加两小时内注册才报
	}
	for _, c := range cases {
		n, ev := Score(ks(c.cats...))
		if n != c.score {
			t.Fatalf("%v → %d want %d (%v)", c.cats, n, c.score, ev)
		}
	}
}

func TestWindowAndRegClose(t *testing.T) {
	base := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	h := time.Hour
	if !WithinWindow(base, base.Add(24*h), WindowGap) || !WithinWindow(base.Add(3*h), base, WindowGap) {
		t.Fatal("within 24h")
	}
	if WithinWindow(base, base.Add(25*h), WindowGap) || WithinWindow(base.Add(30*h), base, WindowGap) {
		t.Fatal("over 24h")
	}
	if ok, m := RegClose(base, base.Add(37*time.Minute)); !ok || m != 37 {
		t.Fatalf("regclose %v %d", ok, m)
	}
	if ok, _ := RegClose(base.Add(3*h), base); ok {
		t.Fatal("3h is not close")
	}
	ev := attachDetails([]Evidence{{Signal: WeakRegClose, Weight: 10}}, map[string]string{WeakRegClose: regDetail(0)})
	if ev[0].Detail != "注册时间相隔不到 1 分钟" {
		t.Fatal(ev[0].Detail)
	}
}
