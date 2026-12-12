package egress

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
)

// 拒绝记录按 risk 的表契约写进 egress_denied_logs；同一 (host, port, ip, reason) 去抖窗口内只写一行。
func TestDenyLogWritesRiskTable(t *testing.T) {
	pool := dbtest.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	l := NewDenyLog(pool, nil)
	done := make(chan struct{})
	go func() { l.Run(ctx); close(done) }()
	now := time.Now().UTC()
	l.Add(Denial{Time: now, Host: "169.254.169.254", Port: 80, IP: netip.MustParseAddr("169.254.169.254"), Reason: ReasonForbiddenIP})
	l.Add(Denial{Time: now.Add(time.Second), Host: "169.254.169.254", Port: 80, IP: netip.MustParseAddr("169.254.169.254"), Reason: ReasonForbiddenIP})
	l.Add(Denial{Time: now, Host: "evil.example.net", Port: 443, Reason: ReasonHostNotAllowed})
	// 反代模式：槽位与路由版本号随记录写下（审查问题 5）；同主机同原因但版本号不同的不被去抖合并
	l.Add(Denial{Time: now, Host: "api.example.com", Reason: ReasonProxyAuthFailed, AssetID: 990001, Slot: SlotPending, Rev: 77})
	l.Add(Denial{Time: now, Host: "api.example.com", Reason: ReasonProxyAuthFailed, AssetID: 990001, Slot: SlotFormal, Rev: 3})
	deadline := time.Now().Add(5 * time.Second)
	var n int
	for time.Now().Before(deadline) {
		_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM egress_denied_logs`).Scan(&n)
		if n >= 4 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	<-done
	if n != 4 {
		t.Fatalf("rows = %d, want 4", n)
	}
	rows, err := pool.Query(context.Background(), `SELECT route_slot, route_rev FROM egress_denied_logs WHERE asset_id = 990001 ORDER BY route_slot`)
	if err != nil {
		t.Fatal(err)
	}
	var got [][2]int64
	for rows.Next() {
		var s int16
		var r int64
		if err := rows.Scan(&s, &r); err != nil {
			t.Fatal(err)
		}
		got = append(got, [2]int64{int64(s), r})
	}
	rows.Close()
	if len(got) != 2 || got[0] != [2]int64{int64(enum.RouteSlotFormal), 3} || got[1] != [2]int64{int64(enum.RouteSlotPending), 77} {
		t.Fatalf("槽位与版本号：%v", got)
	}
	var connectSlotNull bool
	if err := pool.QueryRow(context.Background(), `SELECT route_slot IS NULL AND route_rev IS NULL FROM egress_denied_logs WHERE host = 'evil.example.net'`).
		Scan(&connectSlotNull); err != nil || !connectSlotNull {
		t.Fatalf("CONNECT 模式的槽位应为空: %v %v", connectSlotNull, err)
	}
	var ip, reason string
	var port int
	if err := pool.QueryRow(context.Background(), `SELECT host(ip), port, reason FROM egress_denied_logs WHERE host = '169.254.169.254'`).
		Scan(&ip, &port, &reason); err != nil {
		t.Fatal(err)
	}
	if ip != "169.254.169.254" || port != 80 || reason != ReasonForbiddenIP {
		t.Fatalf("row = %s %d %s", ip, port, reason)
	}
	var nullIP bool
	if err := pool.QueryRow(context.Background(), `SELECT ip IS NULL FROM egress_denied_logs WHERE host = 'evil.example.net'`).Scan(&nullIP); err != nil || !nullIP {
		t.Fatalf("名单外主机的 ip 应为空: %v %v", nullIP, err)
	}
}
