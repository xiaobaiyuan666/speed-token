package egress

import (
	"io"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"speedtoken/server/internal/platform/metrics"
)

func reqCount(mode, result, reason string) float64 {
	return testutil.ToFloat64(egressRequests.WithLabelValues(mode, result, reason))
}

// st_egress_*：CONNECT 拒绝、放行、字节数、活跃连接；反代成功与失败原因；标签里没有主机名与 IP。
func TestEgressMetrics(t *testing.T) {
	echo := startEcho(t)
	res := &seqResolver{answers: [][]netip.Addr{addrs("93.184.216.34")}}
	p, _, _ := newTestProxy(t, Options{Hosts: staticHosts{"api.example.com": {443}}, Resolver: res}, echo)
	addr := serve(t, p)

	denied0, allowed0 := reqCount(modeConnect, "denied", ReasonHostNotAllowed), reqCount(modeConnect, "allowed", "none")
	up0, down0 := testutil.ToFloat64(bytesConnectUp), testutil.ToFloat64(bytesConnectDown)
	if code, _, _ := connect(t, addr, "evil.example.net:443"); code != 403 {
		t.Fatalf("deny code %d", code)
	}
	code, c, br := connect(t, addr, "api.example.com:443")
	if code != 200 {
		t.Fatalf("connect code %d", code)
	}
	if v := testutil.ToFloat64(activeConnect); v != 1 {
		t.Fatalf("active connect = %v", v)
	}
	msg := "ping-metrics\n"
	_, _ = io.WriteString(c, msg)
	got := make([]byte, len(msg))
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(br, got); err != nil {
		t.Fatal(err)
	}
	c.Close()
	deadline := time.Now().Add(5 * time.Second)
	for testutil.ToFloat64(activeConnect) != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if v := testutil.ToFloat64(activeConnect); v != 0 {
		t.Fatalf("active connect after close = %v", v)
	}
	if reqCount(modeConnect, "denied", ReasonHostNotAllowed)-denied0 != 1 || reqCount(modeConnect, "allowed", "none")-allowed0 != 1 {
		t.Fatal("connect request counters")
	}
	for testutil.ToFloat64(bytesConnectDown)-down0 < float64(len(msg)) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if testutil.ToFloat64(bytesConnectUp)-up0 < float64(len(msg)) || testutil.ToFloat64(bytesConnectDown)-down0 < float64(len(msg)) {
		t.Fatalf("bytes up %v down %v", testutil.ToFloat64(bytesConnectUp)-up0, testutil.ToFloat64(bytesConnectDown)-down0)
	}

	// 反代：成功一次、代理鉴权失败一次
	k := newRevKit(t, nil)
	upSrv := startUpstream(t, k.ca, nil)
	okFP := startFakeProxy(t, "http", "alice", "right", upSrv, nil)
	k.expose(okFP)
	_, extOK := k.route(SlotFormal, "https://"+upHost, pAddr("http", okFP.port(), "alice", "right"), 1)
	ok0, auth0 := reqCount(modeReverse, "ok", "none"), reqCount(modeReverse, "failed", ReasonProxyAuthFailed)
	if resp, _ := k.do("GET", "/x/"+extOK+"/f/v1/echo", nil); resp.StatusCode != 200 {
		t.Fatalf("reverse ok %d", resp.StatusCode)
	}
	badFP := startFakeProxy(t, "socks5", "alice", "right", upSrv, nil)
	k.expose(badFP)
	_, extBad := k.route(SlotFormal, "https://"+upHost, pAddr("socks5", badFP.port(), "alice", "wrong"), 2)
	if resp, _ := k.do("GET", "/x/"+extBad+"/f/v1/echo", nil); resp.StatusCode != 502 {
		t.Fatalf("reverse auth fail %d", resp.StatusCode)
	}
	if reqCount(modeReverse, "ok", "none")-ok0 != 1 || reqCount(modeReverse, "failed", ReasonProxyAuthFailed)-auth0 != 1 {
		t.Fatalf("reverse counters ok %v auth %v", reqCount(modeReverse, "ok", "none")-ok0, reqCount(modeReverse, "failed", ReasonProxyAuthFailed)-auth0)
	}
	if v := testutil.ToFloat64(activeReverse); v != 0 {
		t.Fatalf("active reverse = %v", v)
	}

	rec := httptest.NewRecorder()
	metrics.Handler(metrics.NewRegistry(Collectors()...)).ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	out := rec.Body.String()
	for _, leak := range []string{"evil.example.net", "api.example.com", upHost, "93.184.216.34", "alice", proxyHost} {
		if strings.Contains(out, leak) {
			t.Fatalf("label leaked %q", leak)
		}
	}
	if !strings.Contains(out, "st_egress_connections_active") || !strings.Contains(out, "st_egress_bytes_total") {
		t.Fatal("egress metrics missing from exposition")
	}
}

// busy 三种 mode 在进程启动时就以 0 出现（不加 1），第一次名额用尽 increase() 才算得出 0 → 1。
func TestEgressBusySeriesPrecreated(t *testing.T) {
	for _, m := range []string{modeConnect, modePlain, modeReverse} {
		if _, ok := reqCache.Load(reqKey{m, "busy", "none"}); !ok {
			t.Errorf("busy series for mode %s not pre-created", m)
		}
	}
	reg := prometheus.NewRegistry()
	reg.MustRegister(egressRequests)
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "result" && lp.GetValue() == "busy" {
					n++
				}
			}
		}
	}
	if n < 3 {
		t.Fatalf("busy series exported = %d, want ≥ 3", n)
	}
}
