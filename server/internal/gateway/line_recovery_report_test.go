package gateway

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

func recoveryRequest(g *Gateway, role int16) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", "/api/admin/market-supply/recovery", nil)
	if role != 0 {
		r = r.WithContext(auth.WithStaff(context.Background(), &auth.Session{Realm: "staff", SubjectID: 67, Role: role}))
	}
	rec := httptest.NewRecorder()
	httpx.Handle(g.recoveryReport).ServeHTTP(rec, r)
	return rec
}

func TestRecoveryReportAccess(t *testing.T) {
	for _, x := range []struct {
		role int16
		code int
	}{{0, 401}, {enum.RoleFinance, 403}, {enum.RoleOperator, 503}, {enum.RoleSuper, 503}} {
		rec := recoveryRequest(&Gateway{}, x.role)
		if rec.Code != x.code {
			t.Errorf("role %d status %d", x.role, rec.Code)
		}
	}
}

func TestRecoveryReportShared(t *testing.T) {
	a := newWorld(t)
	l := a.simpleModel("recovery-admin", "ok")
	key := lineKey{id: l.ID, callType: enum.CallChat, stream: true}
	read := func() recoverySummary {
		t.Helper()
		rec := recoveryRequest(a.g, enum.RoleOperator)
		var report recoverySummary
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &report) != nil {
			t.Fatal(rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Cache-Control") != "private, no-store" || strings.Contains(rec.Body.String(), "{lines-v1}") {
			t.Fatal("exposed shared key or cached")
		}
		if report.AsOf.Sub(report.From) < 59*time.Minute || report.AsOf.Sub(report.From) >= time.Hour {
			t.Fatal(report)
		}
		return report
	}
	original := read()
	now := original.AsOf
	state := &lineState{generation: 34, delay: lineCooldown, until: now.Add(time.Minute), expires: now.Add(10 * time.Minute)}
	set := func(k lineKey, old string, next *lineState, event string) {
		t.Helper()
		if ok, _ := a.g.swapLine(k, old, next, now, event); !ok {
			t.Fatal("shared write", k)
		}
	}
	set(key, "", state, "open")
	if ok, _ := a.g.swapLine(key, "", state, now, "open"); ok {
		t.Fatal("stale write succeeded")
	}
	due, probe, observing, hidden := *state, *state, *state, *state
	due.until = now.Add(-time.Second)
	probe.probing = true
	observing.until = time.Time{}
	observing.window = now.Add(lineProbation)
	hidden.until = time.Time{}
	hidden.delay = 0
	hidden.window = now.Add(lineFailureWindow)
	// 同一挂牌的各类请求必须分开统计。单次异常尚未进入冷却，不应显示。
	for ct, s := range map[int16]*lineState{enum.CallResponses: &due, enum.CallMessages: &probe, enum.CallRerank: &observing, enum.CallEmbeddings: &hidden} {
		set(lineKey{id: l.ID, callType: ct}, "", s, "")
	}
	before := a.rdb.Get(a.ctx, key.redisKey()).Val()
	result := read()
	if len(result.Items) != 4 || result.Events["open"] != original.Events["open"]+1 {
		t.Fatal(result)
	}
	for i, stage := range []string{"cooling", "trial", "due", "probation"} {
		line := result.Items[i]
		if line.Stage != stage || line.Model != "recovery-admin" || line.Listing != l.Ext || line.Short != l.Short || (line.Until == nil) != (stage == "due") {
			t.Fatal(line)
		}
	}
	if before != a.rdb.Get(a.ctx, key.redisKey()).Val() {
		t.Fatal("report changed recovery lease")
	}
	a.exec(`UPDATE listings SET status=$2,pause_reason='seller' WHERE id=$1`, l.ID, enum.ListingPaused)
	if next := read(); len(next.Items) != 0 || next.Events["open"] != result.Events["open"] {
		t.Fatal(next)
	}
}

func TestRecoveryReportWindow(t *testing.T) {
	for _, k := range []string{"st:other", "st:gw:{lines-v1}:2:1:yes", "st:gw:{lines-v1}:2:88:true", "st:gw:{lines-v1}:0:1:true", "st:gw:{lines-v1}:index"} {
		if _, ok := recoveryKey(k); ok {
			t.Fatal(k)
		}
	}
	now := time.Now().UTC()
	key := lineKey{id: 2222, callType: enum.CallMessages, stream: true}
	for _, s := range []*lineState{nil, {expires: now}, {expires: now.Add(time.Minute), delay: lineCooldown, window: now}, {expires: now.Add(time.Minute), failures: 2, window: now.Add(time.Second)}} {
		if _, ok := observedLine(key, s, now); ok {
			t.Fatal(s)
		}
	}
}
