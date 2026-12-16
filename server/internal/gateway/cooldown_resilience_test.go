package gateway

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/redisx"
)

// 使用隔离测试库的真实 Redis，只生成临时挂牌号。注入的时钟只推进网关判定。
type recoveryFixture struct {
	g           *Gateway
	now         time.Time
	main, spare *Listing
}

func newRecoveryFixture(t *testing.T) *recoveryFixture {
	f := &recoveryFixture{g: &Gateway{rdb: testRedis(t), tMax: time.Minute}, now: time.Now().UTC().Truncate(time.Second), main: &Listing{ID: ids.New()}, spare: &Listing{ID: ids.New()}}
	f.g.setNow(func() time.Time { return f.now })
	return f
}
func (f *recoveryFixture) plan() *plan {
	return &plan{cands: []*Listing{f.main, f.spare}, tried: map[int64]bool{}, sorted: true, sticky: f.main}
}
func (f *recoveryFixture) key() lineKey {
	return lineKey{id: f.main.ID, callType: enum.CallChat, stream: true}
}
func (f *recoveryFixture) pick() target {
	return (&exchange{g: f.g, ct: enum.CallChat, stream: true}).selectLine(f.plan(), nil)
}
func (f *recoveryFixture) finish(tg target, code string) {
	f.g.observeLine(tg, &Meter{ListingID: tg.listing.ID, CallType: enum.CallChat, IsStream: true, StatusCode: 200, ErrorCode: code, EndedAt: f.now})
}
func (f *recoveryFixture) preview() routeSummary {
	var out routeSummary
	(&exchange{g: f.g, ct: enum.CallChat, stream: true}).selectLine(f.plan(), &out)
	return out
}

func TestSupplyCooldownFailoverProbation(t *testing.T) {
	f := newRecoveryFixture(t)
	f.finish(f.pick(), "rate_limit_exceeded")
	f.now = f.now.Add(lineCooldown)
	trial := f.pick()
	if !trial.trial {
		t.Fatal("missing initial trial")
	}
	f.finish(trial, "")
	f.now = f.now.Add(10 * time.Second)
	f.g.lineIO.retryAt.Store(time.Now().Add(time.Minute).UnixNano())
	f.finish(f.pick(), "upstream_error")
	if v := f.preview(); v.Cooling != 1 || v.CoolingCheckSeconds != 60 || v.CoolingShared {
		t.Fatalf("Redis outage lost relapse window %+v", v)
	}
}

func TestSupplyCooldownLocalOverflow(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	// 临时填满容量索引。只清理本测试的临时成员，其他测试的线路不动。
	key := redisx.Key("gw", "{lines-v1}", "index")
	members := make([]redis.Z, lineStateLimit)
	names := make([]any, len(members))
	for i := range members {
		names[i] = ids.Encode(ids.New())
		members[i] = redis.Z{Score: float64(time.Now().Add(time.Minute).UnixMilli()), Member: names[i]}
	}
	if err := f.g.rdb.ZAdd(ctx, key, members...).Err(); err != nil {
		t.Fatal(err)
	}
	defer f.g.rdb.ZRem(ctx, key, names...)
	// 实例恰好已镜像全部共享观测。共享缓存能重读的非试回条目可以让位给本机独有的观测。
	for range lineStateLimit {
		k := lineKey{id: ids.New(), callType: enum.CallChat}
		f.g.lines.add(k, f.now).observed = 1
	}
	f.finish(f.pick(), "rate_limit_exceeded")
	if v := f.preview(); v.Cooling != 1 || v.CoolingCheckSeconds != 30 || v.CoolingShared {
		t.Fatalf("lost local cooldown at capacity %+v", v)
	}
	if got := f.pick(); got.listing != f.spare || len(f.g.lines.states) != lineStateLimit {
		t.Fatal("local limit not respected")
	}
	f.now = f.now.Add(lineCooldown)
	a, b := f.pick(), f.pick()
	if !a.trial || a.listing != f.main || b.trial || b.listing != f.spare {
		t.Fatal("local trial exclusivity")
	}
	f.finish(a, "")
	if k := f.g.rdb.Exists(ctx, f.key().redisKey()).Val(); k != 0 {
		t.Fatal("wrote back local-only observation")
	}
}

func TestSupplyCooldownLateSnapshotDuringOutage(t *testing.T) {
	f := newRecoveryFixture(t)
	f.finish(f.pick(), "rate_limit_exceeded")
	stale := f.g.readLines(f.plan(), f.key())
	if stale == nil {
		t.Fatal("expected shared view")
	}
	f.now = f.now.Add(lineCooldown)
	trial := f.pick()
	if !trial.trial {
		t.Fatal("missing trial")
	}
	f.finish(trial, "")
	// 冷却中的旧快照迟于恢复才完成选择，不能回写本机并在断连时重开试回。
	stale.selectLine(f.g, f.plan(), f.key(), nil)
	f.g.lineIO.retryAt.Store(time.Now().Add(time.Minute).UnixNano())
	if got := f.pick(); got.listing != f.main || got.trial {
		t.Fatal("outdated observation overrode confirmed recovery")
	}
}

func TestSupplyCooldownPreviewPhases(t *testing.T) {
	f := newRecoveryFixture(t)
	x := &exchange{g: f.g, ct: enum.CallChat, stream: true}
	preview := func() routeSummary {
		var r routeSummary
		x.selectLine(&plan{pinned: f.main}, &r)
		return r
	}
	f.finish(f.pick(), "rate_limit_exceeded")
	if v := preview(); !v.PinnedCooling || v.CoolingCheckSeconds != 30 || !v.CoolingShared || v.PinnedRecovery != "" {
		t.Fatal(v)
	}
	f.now = f.now.Add(lineCooldown)
	for range 2 {
		if v := preview(); v.PinnedCooling || v.CoolingDue != 1 || v.PinnedRecovery != "due" || !v.CoolingShared || v.Recovering != 0 {
			t.Fatal(v)
		}
	}
	trial := f.pick()
	if !trial.trial {
		t.Fatal("preview acquired trial")
	}
	pinned := preview()
	if !pinned.PinnedCooling || pinned.Recovering != 1 || pinned.CoolingCheckSeconds != 0 || !pinned.CoolingShared {
		t.Fatalf("active trial %+v", pinned)
	}
	f.finish(trial, "")
	v := preview()
	if v.CoolingDue != 0 || v.CoolingProbation != 1 || v.PinnedRecovery != "probation" || v.PinnedCooling || !v.CoolingShared {
		t.Fatal(v)
	}
	f.g.lineIO.retryAt.Store(time.Now().Add(time.Minute).UnixNano())
	second := x.selectLine(&plan{pinned: f.spare}, nil)
	f.finish(second, "rate_limit_exceeded")
	x.selectLine(&plan{cands: []*Listing{f.spare}, tried: map[int64]bool{}}, &v)
	if v.CoolingKept != 1 || !v.CoolingMixed || v.CoolingShared {
		t.Fatalf("mixed preview %+v", v)
	}
	f.now = f.now.Add(lineProbation)
	if v := preview(); v.PinnedRecovery != "" || v.CoolingDue != 0 || v.CoolingProbation != 0 {
		t.Fatal(v)
	}
}

func TestSupplyCooldownOutcomes(t *testing.T) {
	f := newRecoveryFixture(t)
	expected := map[string]float64{"limited": 1, "trial": 3, "trial_success": 1, "trial_failed": 1, "trial_released": 1, "relapse": 1, "recovered": 1, "reopen": 2}
	counter := func(event string) float64 { return testutil.ToFloat64(lineCooldownEvents.WithLabelValues(event)) }
	for e := range expected {
		expected[e] += counter(e)
	}
	f.finish(f.pick(), "rate_limit_exceeded")
	f.now = f.now.Add(lineCooldown)
	abandoned := f.pick()
	f.finish(abandoned, "client_disconnected")
	fresh := f.pick()
	if !fresh.trial {
		t.Fatal("neutral cancellation held lease")
	}
	f.finish(fresh, "upstream_error")
	if v := f.preview(); v.CoolingCheckSeconds != 60 {
		t.Fatal(v)
	}
	f.now = f.now.Add(2 * lineCooldown)
	f.finish(f.pick(), "")
	f.now = f.now.Add(lineProbation - time.Second)
	f.finish(f.pick(), "upstream_error")
	if v := f.preview(); v.CoolingCheckSeconds != 120 {
		t.Fatal(v)
	}
	for e, want := range expected {
		if got := counter(e); got != want {
			t.Errorf("event %s got %v want %v", e, got, want)
		}
	}
}
