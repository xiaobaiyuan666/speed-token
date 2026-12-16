package verification

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
)

// ---- HTTP 调用助手：直接调处理函数（会话放进 context，跳过 cookie 中间件）----

func serve(t testing.TB, pattern string, h httpx.HandlerFunc, method, path string, body any, ctx context.Context) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(pattern, httpx.Handle(h))
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w
}

func asUser(uid int64) context.Context {
	return auth.WithUser(context.Background(), &auth.Session{Realm: "user", SubjectID: uid})
}

func asStaff(sid int64) context.Context {
	return auth.WithStaff(context.Background(), &auth.Session{Realm: "staff", SubjectID: sid, Role: enum.RoleOperator})
}

func errCode(t testing.TB, w *httptest.ResponseRecorder) string {
	t.Helper()
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &e)
	return e.Error.Code
}

func groupStatusOf(r *reportRow, g Group) Status { return r.Items.Groups[g].Status }

// ---- 上架验真：正常、计量虚报、ID 重复、上游 500、灰区加测 ----

func TestListingVerificationOutcomes(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	cases := []struct {
		name       string
		prober     *fakeProber
		wantStatus int16
		wantVerd   int16
		check      func(t *testing.T, r *reportRow)
	}{
		{"pass", &fakeProber{}, enum.ListingPendingReview, enum.VerdictPass, func(t *testing.T, r *reportRow) {
			for _, g := range []Group{GroupAddress, GroupConnect, GroupStream, GroupIdentity, GroupMetering} {
				if groupStatusOf(r, g) != StPass {
					t.Errorf("group %s = %s", g, groupStatusOf(r, g))
				}
			}
			// 未声明能力也实测（只记录，功能声明组按通过展示）；长上下文未声明仍跳过
			if groupStatusOf(r, GroupCapability) != StPass || groupStatusOf(r, GroupLongContext) != StSkipped {
				t.Error("capability should be info-only pass, long context skipped")
			}
		}},
		{"inflate", &fakeProber{inflate: true}, enum.ListingRejected, enum.VerdictFail, func(t *testing.T, r *reportRow) {
			if groupStatusOf(r, GroupMetering) != StFail || r.Items.Groups[GroupMetering].Reason != ReasonUsageInflated {
				t.Errorf("metering %+v", r.Items.Groups[GroupMetering])
			}
		}},
		{"fixedid", &fakeProber{fixedID: true}, enum.ListingRejected, enum.VerdictFail, func(t *testing.T, r *reportRow) {
			if r.Items.Groups[GroupMetering].Reason != ReasonDuplicateID {
				t.Errorf("metering %+v", r.Items.Groups[GroupMetering])
			}
		}},
		{"e500", &fakeProber{status: 500}, enum.ListingRejected, enum.VerdictFail, func(t *testing.T, r *reportRow) {
			if r.Items.Groups[GroupConnect].Reason != ReasonUpstream || groupStatusOf(r, GroupMetering) != StSkipped {
				t.Errorf("connect %+v metering %s", r.Items.Groups[GroupConnect], groupStatusOf(r, GroupMetering))
			}
			if derefStr(r.ErrorCode) != ReasonUpstream {
				t.Errorf("error code %v", r.ErrorCode)
			}
		}},
		{"e401", &fakeProber{status: 401}, enum.ListingRejected, enum.VerdictFail, nil},
		{"gray", &fakeProber{adText: true}, enum.ListingPendingReview, enum.VerdictGray, func(t *testing.T, r *reportRow) {
			gr := r.Items.Groups[GroupIdentity]
			if gr.Status != StGray || !gr.Retested || len(gr.Round1) == 0 || !r.GrayFlag {
				t.Errorf("identity %+v gray_flag %v", gr, r.GrayFlag)
			}
			if r.Suspicion == nil || *r.Suspicion == 0 {
				t.Error("suspicion score")
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, pool, enum.ListingVerifying, nil, nil)
			c.prober.prices = f.prices
			baselineForFake(t, pool, f.model, 0, 100000)
			s, ch := newTestService(t, pool, c.prober)
			id, err := StartListingVerification(ctx, pool, f.listingID, 0, f.sellerID)
			if err != nil {
				t.Fatal(err)
			}
			runAll(t, s)
			r, err := getReport(ctx, pool, id)
			if err != nil {
				t.Fatal(err)
			}
			if r.State != StateFinished || r.Verdict == nil || *r.Verdict != c.wantVerd {
				t.Fatalf("state %v verdict %v items %+v", r.State, r.Verdict, r.Items.Groups)
			}
			st, _, vs, last := f.listing(t)
			if st != c.wantStatus {
				t.Fatalf("listing status %d want %d", st, c.wantStatus)
			}
			if c.wantVerd == enum.VerdictPass && (vs != enum.VerifyVerified || last == nil || *last != id) {
				t.Fatalf("verify_status %d last %v", vs, last)
			}
			if c.wantVerd == enum.VerdictGray && vs != enum.VerifyRechecking {
				t.Fatalf("gray verify_status %d", vs)
			}
			if len(ch.requests) != 1 || len(ch.releases) != 1 {
				t.Fatalf("channel requests %v releases %v", ch.requests, ch.releases)
			}
			// 探针明细与报告一致；费用按挂牌价、平台承担
			var n int32
			var sum int64
			if err := pool.QueryRow(ctx, `SELECT count(*), COALESCE(sum(cost_micros), 0) FROM verification_probe_calls WHERE report_id = $1`, id).Scan(&n, &sum); err != nil {
				t.Fatal(err)
			}
			if n != r.ProbeCalls || sum != r.CostMicros || n == 0 {
				t.Fatalf("probe calls %d/%d cost %d/%d", n, r.ProbeCalls, sum, r.CostMicros)
			}
			if c.wantVerd != enum.VerdictFail || c.name == "inflate" || c.name == "fixedid" {
				if r.CostMicros <= 0 || r.TokensUsed <= 0 {
					t.Fatalf("cost %d tokens %d", r.CostMicros, r.TokensUsed)
				}
			}
			if c.check != nil {
				c.check(t, r)
			}
			a, err := ApprovalCheck(ctx, pool, f.listingID)
			if err != nil {
				t.Fatal(err)
			}
			if a.CanApprove != (c.wantVerd == enum.VerdictPass) {
				t.Fatalf("approval %+v", a)
			}
		})
	}
}

func TestCapabilityAndLongContext(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	ctxLen := 4000
	answer := func(req ProbeRequest) string {
		p := promptText(req)
		switch {
		case strings.Contains(p, "JSON"):
			return `{"ok": true}`
		case strings.Contains(p, "color"):
			return "red"
		}
		return "OK"
	}
	for _, echo := range []bool{true, false} {
		f := newFixture(t, pool, enum.ListingVerifying, map[string]bool{"tools": true, "json_output": true, "vision": true}, &ctxLen)
		baselineForFake(t, pool, f.model, 0, 100000)
		fp := &fakeProber{prices: f.prices, answer: answer, echoPass: echo}
		s, _ := newTestService(t, pool, fp)
		id, err := StartListingVerification(ctx, pool, f.listingID, 0, f.sellerID)
		if err != nil {
			t.Fatal(err)
		}
		runAll(t, s)
		r, _ := getReport(ctx, pool, id)
		if groupStatusOf(r, GroupCapability) != StPass {
			t.Fatalf("capability %+v", r.Items.Groups[GroupCapability])
		}
		lc := r.Items.Groups[GroupLongContext]
		if echo && lc.Status != StPass || !echo && (lc.Status != StFail || lc.Reason != ReasonLongContext) {
			t.Fatalf("echo=%v long context %+v", echo, lc)
		}
		st, _, _, _ := f.listing(t)
		if echo && st != enum.ListingPendingReview || !echo && st != enum.ListingRejected {
			t.Fatalf("echo=%v status %d", echo, st)
		}
	}
	// 声明支持工具调用而上游不返回 tool_calls → 功能声明失败
	f := newFixture(t, pool, enum.ListingVerifying, map[string]bool{"tools": true}, nil)
	baselineForFake(t, pool, f.model, 0, 100000)
	fp := &noToolsProber{fakeProber{prices: f.prices}}
	s, _ := newTestService(t, pool, fp)
	id, _ := StartListingVerification(ctx, pool, f.listingID, 0, f.sellerID)
	runAll(t, s)
	r, _ := getReport(ctx, pool, id)
	if r.Items.Groups[GroupCapability].Reason != ReasonFeature {
		t.Fatalf("capability %+v", r.Items.Groups[GroupCapability])
	}
}

type noToolsProber struct{ fakeProber }

func (p *noToolsProber) Call(ctx context.Context, req ProbeRequest) ProbeResult {
	req.Tools = nil
	return p.fakeProber.Call(ctx, req)
}

func TestTokenBudget(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingVerifying, nil, nil)
	baselineForFake(t, pool, f.model, 0, 100000)
	fp := &fakeProber{prices: f.prices}
	s, _ := newTestService(t, pool, fp)
	s.OverrideParams = func(p *params) { p.VerifyTokenBudget = 400; p.IDUniquenessN = 3; p.RateProbeSeconds = 1 }
	id, _ := StartListingVerification(ctx, pool, f.listingID, 0, f.sellerID)
	runAll(t, s)
	r, _ := getReport(ctx, pool, id)
	if r.TokensUsed > 400 {
		t.Fatalf("tokens %d exceed budget", r.TokensUsed)
	}
	// 预算不够跑完必过项：计量组失败（不能放行）
	if r.Verdict == nil || *r.Verdict != enum.VerdictFail {
		t.Fatalf("verdict %v groups %+v", r.Verdict, r.Items.Groups[GroupMetering])
	}
}

// ---- 在售挂牌：指纹抽检两次灰区暂停、计量抽检虚报暂停、重新验真自动恢复 ----

func TestSamplingFingerprintTwiceGrayPauses(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingListed, nil, nil)
	baselineForFake(t, pool, f.model, 0, 100000)
	fp := &fakeProber{prices: f.prices, adText: true}
	s, _ := newTestService(t, pool, fp)
	// 最近做过全量和计量，只差指纹抽检
	mustExec(t, pool, `INSERT INTO verification_reports (id, listing_id, trigger, state, scope, verdict, created_at, started_at, finished_at)
		VALUES ($1, $2, 1, 3, 1, 1, now() - interval '13 hours', now() - interval '13 hours', now() - interval '13 hours')`, ids.New(), f.listingID)
	mustExec(t, pool, `INSERT INTO verification_reports (id, listing_id, trigger, state, scope, verdict) VALUES ($1, $2, 2, 3, 5, 1)`, ids.New(), f.listingID)
	n, err := s.ScheduleSampling(ctx)
	if err != nil || n != 1 {
		t.Fatalf("schedule %d %v", n, err)
	}
	first := latestReport(t, pool, f.listingID)
	if first.Scope != ScopeIdentity || first.Trigger != enum.TriggerSample {
		t.Fatalf("scope %v trigger %d", first.Scope, first.Trigger)
	}
	mustExec(t, pool, `UPDATE verification_reports SET not_before = now() WHERE id = $1`, first.ID)
	runAll(t, s)
	st, _, vs, _ := f.listing(t)
	if st != enum.ListingListed || vs != enum.VerifyRechecking {
		t.Fatalf("after first gray: status %d verify %d", st, vs)
	}
	retest := latestReport(t, pool, f.listingID)
	if retest.RetestOf == nil || *retest.RetestOf != first.ID || retest.State != StateQueued || !retest.NotBefore.After(time.Now().Add(5*time.Minute)) {
		t.Fatalf("retest %+v", retest)
	}
	// 2 小时内加测（这里直接到期）
	mustExec(t, pool, `UPDATE verification_reports SET not_before = now() WHERE id = $1`, retest.ID)
	runAll(t, s)
	st, reason, vs, _ := f.listing(t)
	if st != enum.ListingPaused || reason != enum.PauseFingerprint || vs != enum.VerifySuspended {
		t.Fatalf("after second gray: %d %s %d", st, reason, vs)
	}
	// 默认暂停实现入队 deployment.block 并写审计
	var tasks, audits int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM engine_sync_tasks WHERE kind = $1 AND object_id = $2`, outbox.KindDeploymentBlock, ids.Format(ids.Listing, f.listingID)).Scan(&tasks)
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action = 'listing.system_pause' AND object_id = $1`, ids.Format(ids.Listing, f.listingID)).Scan(&audits)
	if tasks != 1 || audits != 1 {
		t.Fatalf("block tasks %d audits %d", tasks, audits)
	}
}

func TestMeterSamplingInflatePausesReconcile(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingListed, nil, nil)
	baselineForFake(t, pool, f.model, 0, 100000)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices, inflate: true})
	if _, err := Start(ctx, pool, StartInput{ListingID: f.listingID, Trigger: enum.TriggerSample, Scope: ScopeMeter}); err != nil {
		t.Fatal(err)
	}
	runAll(t, s)
	st, reason, _, _ := f.listing(t)
	if st != enum.ListingPaused || reason != enum.PauseReconcile {
		t.Fatalf("status %d reason %s", st, reason)
	}
}

func TestPausedListingResumesAfterSellerReverify(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingPaused, nil, nil) // pause_reason = unavailable，系统暂停
	baselineForFake(t, pool, f.model, 0, 100000)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices})
	a := &API{S: s}
	w := serve(t, "POST /l/{id}/verifications", a.sellerRequest, "POST", "/l/"+ids.Format(ids.Listing, f.listingID)+"/verifications", nil, asUser(f.sellerID))
	if w.Code != 201 {
		t.Fatalf("request %d %s", w.Code, w.Body)
	}
	runAll(t, s)
	st, reason, vs, _ := f.listing(t)
	if st != enum.ListingListed || reason != "" || vs != enum.VerifyVerified {
		t.Fatalf("status %d reason %q verify %d", st, reason, vs)
	}
	var unblock int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM engine_sync_tasks WHERE kind = $1 AND object_id = $2`, outbox.KindDeploymentUnblock, ids.Format(ids.Listing, f.listingID)).Scan(&unblock)
	if unblock != 1 {
		t.Fatalf("unblock tasks %d", unblock)
	}
	// 历史指纹暂停缺少暂停时刻，不能认作本轮连续通过。保留完整验真结论，不自动恢复。
	f2 := newFixture(t, pool, enum.ListingListed, nil, nil)
	baselineForFake(t, pool, f2.model, 0, 100000)
	f2.setStatus(t, enum.ListingPaused, enum.PauseFingerprint, enum.PausedBySystem)
	if _, err := Start(ctx, pool, StartInput{ListingID: f2.listingID, Trigger: enum.TriggerManual, Scope: ScopeFull, RequestedByType: enum.ActorUser, RequestedBy: f2.sellerID}); err != nil {
		t.Fatal(err)
	}
	runAll(t, s)
	if r := latestReport(t, pool, f2.listingID); r.State != StateFinished || r.Verdict == nil || *r.Verdict != enum.VerdictPass {
		t.Fatalf("legacy pause should retain a completed check, got state=%d verdict=%v", r.State, r.Verdict)
	}
	if st, reason, _, _ := f2.listing(t); st != enum.ListingPaused || reason != enum.PauseFingerprint {
		t.Fatalf("fingerprint paused listing changed: %d %s", st, reason)
	}
}

// ---- 卖家申请重新验真：次数上限、状态条件、并发、归属 ----

func TestSellerRequestRules(t *testing.T) {
	pool := dbtest.New(t)
	f := newFixture(t, pool, enum.ListingListed, nil, nil)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices})
	a := &API{S: s}
	path := "/l/" + ids.Format(ids.Listing, f.listingID) + "/verifications"
	post := func(uid int64) *httptest.ResponseRecorder {
		return serve(t, "POST /l/{id}/verifications", a.sellerRequest, "POST", path, nil, asUser(uid))
	}
	if w := post(ids.New()); w.Code != 404 {
		t.Fatalf("other user %d", w.Code)
	}
	// 并发：同一时刻只有一个能建成（其余 409 进行中）
	var wg sync.WaitGroup
	codes := make([]int, 6)
	for i := range codes {
		wg.Add(1)
		go func(i int) { defer wg.Done(); codes[i] = post(f.sellerID).Code }(i)
	}
	wg.Wait()
	created := 0
	for _, c := range codes {
		switch c {
		case 201:
			created++
		case 409:
		default:
			t.Fatalf("unexpected code %d", c)
		}
	}
	if created != 1 {
		t.Fatalf("created %d", created)
	}
	// 完成后再申请两次（共 3 次），第 4 次 429 并给出下次可申请时间
	for i := 0; i < 2; i++ {
		mustExec(t, pool, `UPDATE verification_reports SET state = 3, verdict = 1 WHERE listing_id = $1 AND state IN (1, 2)`, f.listingID)
		if w := post(f.sellerID); w.Code != 201 {
			t.Fatalf("request %d: %d %s", i+2, w.Code, w.Body)
		}
	}
	mustExec(t, pool, `UPDATE verification_reports SET state = 3, verdict = 1 WHERE listing_id = $1 AND state IN (1, 2)`, f.listingID)
	w := post(f.sellerID)
	if w.Code != 429 || errCode(t, w) != "too_many_requests" {
		t.Fatalf("quota %d %s", w.Code, w.Body)
	}
	lw := serve(t, "GET /l/{id}/verifications", a.listForSeller, "GET", path, nil, asUser(f.sellerID))
	var list struct {
		Items []map[string]any `json:"items"`
		Total int64            `json:"total"`
		Quota Quota            `json:"quota"`
	}
	if err := json.Unmarshal(lw.Body.Bytes(), &list); err != nil || lw.Code != 200 {
		t.Fatalf("list %d %s", lw.Code, lw.Body)
	}
	if list.Total != 3 || list.Quota.Used != 3 || list.Quota.NextAvailableAt == nil || list.Items[0]["requested_by"] != "seller" {
		t.Fatalf("list %+v", list)
	}
	// 状态条件
	for _, c := range []struct {
		status   int16
		reason   string
		by       int16
		wantCode int
	}{
		{enum.ListingVerifying, "", 0, 409},
		{enum.ListingPendingReview, "", 0, 409},
		{enum.ListingDraft, "", 0, 409},
		{enum.ListingPaused, enum.PauseSeller, enum.PausedBySeller, 409},
		{enum.ListingPaused, enum.PauseSellerFrozen, enum.PausedBySystem, 403},
		{enum.ListingPaused, enum.PausePriceCap, enum.PausedBySystem, 409},
	} {
		g := newFixture(t, pool, enum.ListingListed, nil, nil)
		g.setStatus(t, c.status, c.reason, c.by)
		w := serve(t, "POST /l/{id}/verifications", a.sellerRequest, "POST", "/l/"+ids.Format(ids.Listing, g.listingID)+"/verifications", nil, asUser(g.sellerID))
		if w.Code != c.wantCode {
			t.Errorf("status %d %s: got %d %s", c.status, c.reason, w.Code, w.Body)
		}
	}
}

// 卖家申请会替换排队中的例行抽检。
func TestSellerRequestReplacesQueuedSampling(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingListed, nil, nil)
	sampleID, err := Start(ctx, pool, StartInput{ListingID: f.listingID, Trigger: enum.TriggerSample, Scope: ScopeMeter, NotBefore: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Start(ctx, pool, StartInput{ListingID: f.listingID, Trigger: enum.TriggerSample, Scope: ScopeMeter}); !errors.Is(err, ErrActive) {
		t.Fatalf("second sample: %v", err)
	}
	if _, err := Start(ctx, pool, StartInput{ListingID: f.listingID, Trigger: enum.TriggerManual, RequestedByType: enum.ActorUser, RequestedBy: f.sellerID, ReplaceQueuedSampling: true}); err != nil {
		t.Fatal(err)
	}
	r, _ := getReport(ctx, pool, sampleID)
	if r.State != StateCancelled {
		t.Fatalf("sample state %v", r.State)
	}
}

// ---- 围栏、取消、验真通道 ----

func TestFenceAndCancel(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingVerifying, nil, nil)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices})
	id, _ := StartListingVerification(ctx, pool, f.listingID, 0, f.sellerID)
	// 撤回：排队中的直接取消
	if n, err := CancelForListing(ctx, pool, f.listingID, "withdrawn"); err != nil || n != 1 {
		t.Fatalf("cancel %d %v", n, err)
	}
	if r, _ := getReport(ctx, pool, id); r.State != StateCancelled {
		t.Fatalf("state %v", r.State)
	}
	// 执行中：围栏令牌不符的执行者不能写结果
	id2, _ := StartListingVerification(ctx, pool, f.listingID, 0, f.sellerID)
	mustExec(t, pool, `UPDATE verification_reports SET state = 2, attempts = 2, lease_until = now() + interval '1 minute' WHERE id = $1`, id2)
	if err := s.Execute(ctx, id2, 1); !errors.Is(err, errFenced) {
		t.Fatalf("stale fence: %v", err)
	}
	// 执行到一半被取消：后续写进度失败，挂牌状态不变
	slow := &cancelProber{fakeProber: fakeProber{prices: f.prices}, pool: pool, listing: f.listingID, after: 2}
	s.Prober = slow
	if err := s.Execute(ctx, id2, 2); !errors.Is(err, errFenced) {
		t.Fatalf("cancelled mid-run: %v", err)
	}
	if st, _, _, _ := f.listing(t); st != enum.ListingVerifying {
		t.Fatalf("listing changed: %d", st)
	}
	r, _ := getReport(ctx, pool, id2)
	if r.State != StateCancelled || r.Verdict != nil {
		t.Fatalf("report %v %v", r.State, r.Verdict)
	}
}

// cancelProber 在第 after 次调用时模拟卖家撤回（CancelForListing）。
type cancelProber struct {
	fakeProber
	pool    *pgxpool.Pool
	listing int64
	after   int
}

func (p *cancelProber) Call(ctx context.Context, req ProbeRequest) ProbeResult {
	res := p.fakeProber.Call(ctx, req)
	if p.fakeProber.count() == p.after {
		if _, err := CancelForListing(ctx, p.pool, p.listing, "withdrawn"); err != nil {
			panic(err)
		}
	}
	return res
}

func TestChannelPendingAndFailed(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingVerifying, nil, nil)
	s, ch := newTestService(t, pool, &fakeProber{prices: f.prices})
	ch.pending = true
	id, _ := StartListingVerification(ctx, pool, f.listingID, 0, f.sellerID)
	if n, err := s.RunQueue(ctx); err != nil || n != 0 {
		t.Fatalf("pending channel ran: %d %v", n, err)
	}
	// 超过等待上限 → 出错，不出结论，挂牌仍在验真中
	mustExec(t, pool, `UPDATE verification_reports SET channel_at = now() - interval '1 hour', not_before = now() WHERE id = $1`, id)
	if _, err := s.RunQueue(ctx); err != nil {
		t.Fatal(err)
	}
	r, _ := getReport(ctx, pool, id)
	if r.State != StateError || derefStr(r.ErrorCode) != ReasonChannel || len(ch.releases) != 1 {
		t.Fatalf("report %v %v releases %v", r.State, r.ErrorCode, ch.releases)
	}
	if st, _, _, _ := f.listing(t); st != enum.ListingVerifying {
		t.Fatal("listing should stay verifying")
	}
	// 引擎侧报验真 deployment 不存在：也记出错，不判卖家失败
	ch.pending = false
	s.Prober = &fakeProber{status: 400, reason: ReasonChannel}
	id2, _ := StartListingVerification(ctx, pool, f.listingID, 0, f.sellerID)
	runAll(t, s)
	r, _ = getReport(ctx, pool, id2)
	if r.State != StateError || r.Verdict != nil {
		t.Fatalf("engine channel error: %v %v", r.State, r.Verdict)
	}
	if st, _, _, _ := f.listing(t); st != enum.ListingVerifying {
		t.Fatal("listing should stay verifying")
	}
}

func TestOutboxChannel(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingVerifying, nil, nil)
	ch := OutboxChannel{}
	rep := ids.New()
	if err := ch.Request(ctx, pool, f.listingID, rep); err != nil {
		t.Fatal(err)
	}
	if err := ch.Request(ctx, pool, f.listingID, rep); err != nil { // 幂等
		t.Fatal(err)
	}
	if st, _ := ch.Status(ctx, pool, f.listingID, rep); st != ChannelPending {
		t.Fatal("pending")
	}
	obj := engine.VerifyDeploymentID(ids.Format(ids.Listing, f.listingID))
	var payload []byte
	if err := pool.QueryRow(ctx, `SELECT payload FROM engine_sync_tasks WHERE kind = $1 AND object_id = $2`, outbox.KindDeploymentUpsert, obj).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(payload), `"verify": true`) {
		t.Fatalf("payload %s", payload)
	}
	mustExec(t, pool, `UPDATE engine_sync_tasks SET status = $1 WHERE object_id = $2`, enum.SyncSucceeded, obj)
	if st, _ := ch.Status(ctx, pool, f.listingID, rep); st != ChannelReady {
		t.Fatal("ready")
	}
	mustExec(t, pool, `UPDATE engine_sync_tasks SET status = $1 WHERE object_id = $2`, enum.SyncFailed, obj)
	if st, _ := ch.Status(ctx, pool, f.listingID, rep); st != ChannelFailed {
		t.Fatal("failed")
	}
	if err := ch.Release(ctx, pool, f.listingID, rep); err != nil {
		t.Fatal(err)
	}
}

// ---- 运营：手动触发、灰区裁决、加测 ----

func TestAdminTriggerDecideRerun(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingVerifying, nil, nil)
	baselineForFake(t, pool, f.model, 0, 100000)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices, adText: true})
	a := &API{S: s}
	staff := ids.New()
	id, _ := StartListingVerification(ctx, pool, f.listingID, 0, f.sellerID)
	runAll(t, s)
	vrp := ids.Format(ids.VerifyReport, id)

	// 裁决理由必填
	w := serve(t, "POST /v/{id}/decide", a.adminDecide, "POST", "/v/"+vrp+"/decide", map[string]string{"decision": "approve"}, asStaff(staff))
	if w.Code != 400 {
		t.Fatalf("no reason %d", w.Code)
	}
	w = serve(t, "POST /v/{id}/decide", a.adminDecide, "POST", "/v/"+vrp+"/decide", map[string]string{"decision": "maybe", "reason": "x y"}, asStaff(staff))
	if w.Code != 400 {
		t.Fatalf("bad decision %d", w.Code)
	}
	// 加测（运营）：生成 retest_of 的模型身份抽检
	w = serve(t, "POST /v/{id}/rerun", a.adminRerun, "POST", "/v/"+vrp+"/rerun", nil, asStaff(staff))
	if w.Code != 201 {
		t.Fatalf("rerun %d %s", w.Code, w.Body)
	}
	var rv AdminReportView
	_ = json.Unmarshal(w.Body.Bytes(), &rv)
	if rv.Scope != ScopeIdentity || rv.RetestOf == nil || *rv.RetestOf != vrp {
		t.Fatalf("rerun view %+v", rv.ReportView)
	}
	// 已有进行中 → 再触发 409
	w = serve(t, "POST /v", a.adminTrigger, "POST", "/v", map[string]string{"listing_id": ids.Format(ids.Listing, f.listingID)}, asStaff(staff))
	if w.Code != 409 {
		t.Fatalf("trigger while active %d", w.Code)
	}
	runAll(t, s)
	if a, _ := ApprovalCheck(ctx, pool, f.listingID); a.CanApprove {
		t.Fatal("gray must not be approvable before decision")
	}
	w = serve(t, "POST /v/{id}/decide", a.adminDecide, "POST", "/v/"+vrp+"/decide", map[string]string{"decision": "approve", "reason": "人工复现正常"}, asStaff(staff))
	if w.Code != 200 {
		t.Fatalf("decide %d %s", w.Code, w.Body)
	}
	w = serve(t, "POST /v/{id}/decide", a.adminDecide, "POST", "/v/"+vrp+"/decide", map[string]string{"decision": "reject", "reason": "再改"}, asStaff(staff))
	if w.Code != 409 {
		t.Fatalf("decide twice %d", w.Code)
	}
	ap, _ := ApprovalCheck(ctx, pool, f.listingID)
	if !ap.CanApprove {
		t.Fatalf("approval after decision %+v", ap)
	}
	var audits int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action IN ('verification.decide', 'verification.rerun') AND actor_id = $1`, staff).Scan(&audits)
	if audits != 2 {
		t.Fatalf("audits %d", audits)
	}
	// 管理端列表：灰区待裁决排前；筛选
	lw := serve(t, "GET /v", a.adminList, "GET", "/v?listing_id="+ids.Format(ids.Listing, f.listingID)+"&verdict=gray", nil, asStaff(staff))
	var list httpx.List[AdminReportView]
	if err := json.Unmarshal(lw.Body.Bytes(), &list); err != nil || lw.Code != 200 || list.Total < 1 || list.Items[0].Listing == nil {
		t.Fatalf("admin list %d %s", lw.Code, lw.Body)
	}
	if bad := serve(t, "GET /v", a.adminList, "GET", "/v?state=bogus", nil, asStaff(staff)); bad.Code != 400 {
		t.Fatalf("bad filter %d", bad.Code)
	}
	gw := serve(t, "GET /v/{id}", a.adminGet, "GET", "/v/"+vrp, nil, asStaff(staff))
	if gw.Code != 200 || !strings.Contains(gw.Body.String(), `"checks"`) {
		t.Fatalf("admin get %d", gw.Code)
	}
	// 必过项失败的不能裁决放行
	f2 := newFixture(t, pool, enum.ListingVerifying, nil, nil)
	s.Prober = &fakeProber{status: 500}
	id2, _ := StartListingVerification(ctx, pool, f2.listingID, 0, f2.sellerID)
	runAll(t, s)
	w = serve(t, "POST /v/{id}/decide", a.adminDecide, "POST", "/v/"+ids.Format(ids.VerifyReport, id2)+"/decide", map[string]string{"decision": "approve", "reason": "强制"}, asStaff(staff))
	if w.Code != 409 {
		t.Fatalf("force approve failed report %d", w.Code)
	}
	// 已驳回的挂牌不能手动触发
	w = serve(t, "POST /v", a.adminTrigger, "POST", "/v", map[string]string{"listing_id": ids.Format(ids.Listing, f2.listingID)}, asStaff(staff))
	if w.Code != 409 {
		t.Fatalf("trigger rejected %d", w.Code)
	}
}

// ---- 基线与题库 ----

func TestBaselinesAndQuestionBank(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingVerifying, nil, nil)
	s, _ := newTestService(t, pool, &fakeProber{})
	a := &API{S: s}
	staff := ids.New()
	post := func(body any) *httptest.ResponseRecorder {
		return serve(t, "POST /b", a.baselinesPost, "POST", "/b", body, asStaff(staff))
	}
	min := int64(600000)
	w := post(map[string]any{"type": "baseline", "model_code": f.model, "version": "2026-11", "tokenizer_samples": map[string]any{"tk-1": map[string]int{"in": 12}},
		"answer_profile": map[string]any{"score_min_ppm": min}, "perf_range": map[string]any{"tps_max": 120.0}})
	if w.Code != 201 {
		t.Fatalf("create baseline %d %s", w.Code, w.Body)
	}
	if w := post(map[string]any{"type": "baseline", "model_code": f.model, "version": "2026-11"}); w.Code != 409 {
		t.Fatalf("duplicate %d", w.Code)
	}
	if w := post(map[string]any{"type": "baseline", "model_code": "no-such-model", "version": "v1"}); w.Code != 400 {
		t.Fatalf("unknown model %d", w.Code)
	}
	if w := post(map[string]any{"type": "baseline", "model_code": f.model, "version": "bad version!"}); w.Code != 400 {
		t.Fatalf("bad version %d", w.Code)
	}
	if w := post(map[string]any{"type": "baseline", "model_code": f.model, "version": "v2", "perf_range": map[string]any{"tps_min": 10.0, "tps_max": 5.0}}); w.Code != 400 {
		t.Fatalf("bad range %d", w.Code)
	}
	b, err := LoadBaseline(ctx, pool, f.model)
	if err != nil || b == nil || b.Version != "2026-11" || b.Tokenizer["tk-1"].In != 12 || *b.Answer.ScoreMinPPM != min {
		t.Fatalf("load baseline %+v %v", b, err)
	}
	var active *string
	_ = pool.QueryRow(ctx, `SELECT baseline_version FROM models_catalog WHERE model_code = $1`, f.model).Scan(&active)
	if active == nil || *active != "2026-11" {
		t.Fatalf("catalog baseline_version %v", active)
	}
	// 登记但不启用：模型当前基线不变，LoadBaseline 仍取当前启用的版本
	if w := post(map[string]any{"type": "baseline", "model_code": f.model, "version": "2026-12", "activate": false}); w.Code != 201 {
		t.Fatalf("create inactive %d %s", w.Code, w.Body)
	}
	if b, _ := LoadBaseline(ctx, pool, f.model); b.Version != "2026-11" {
		t.Fatalf("active baseline %s", b.Version)
	}
	// 题集：加密存放，probe 能解，api（只读）列表不含题目
	w = post(map[string]any{"type": "question_set", "set_version": "qs-2026-11", "questions": []any{
		map[string]any{"kind": "question_set", "model_scope": []string{f.model}, "payload": map[string]any{"ref": "q1", "prompt": "2+2?", "answer": "4"}},
		map[string]any{"kind": "tokenizer", "payload": map[string]any{"ref": "tk-1", "prompt": "SECRET-TOKENIZER-PROMPT"}},
	}})
	if w.Code != 201 || strings.Contains(w.Body.String(), "SECRET") {
		t.Fatalf("create set %d %s", w.Code, w.Body)
	}
	var setView QuestionSetView
	_ = json.Unmarshal(w.Body.Bytes(), &setView)
	if setView.Enabled != 2 || setView.Counts["question_set"] != 1 {
		t.Fatalf("set view %+v", setView)
	}
	var raw []byte
	_ = pool.QueryRow(ctx, `SELECT payload_enc FROM verification_questions WHERE set_version = 'qs-2026-11' AND kind = 1`).Scan(&raw)
	if bytes.Contains(raw, []byte("SECRET")) {
		t.Fatal("question stored in plaintext")
	}
	if w := post(map[string]any{"type": "question_set", "set_version": "qs-2026-11", "questions": []any{
		map[string]any{"kind": "tokenizer", "payload": map[string]any{"ref": "x", "prompt": "y"}}}}); w.Code != 409 {
		t.Fatalf("set exists %d", w.Code)
	}
	if w := post(map[string]any{"type": "question_set", "set_version": "qs-bad", "questions": []any{
		map[string]any{"kind": "question_set", "payload": map[string]any{"ref": "x", "prompt": "y"}}}}); w.Code != 400 {
		t.Fatalf("missing answer %d", w.Code)
	}
	bank, err := LoadBank(ctx, pool, s.Opener, f.model)
	if err != nil {
		t.Fatal(err)
	}
	if qs := bank.ByKind[enum.QuestionSet]; len(qs) != 1 || qs[0].Prompt != "2+2?" {
		t.Fatalf("bank questions %+v", qs)
	}
	if tk := bank.ByKind[enum.QuestionTokenizer]; len(tk) != 1 || tk[0].Prompt != "SECRET-TOKENIZER-PROMPT" {
		t.Fatalf("bank tokenizer %+v", tk)
	}
	if len(bank.ByKind[enum.QuestionMeter]) != len(builtin[enum.QuestionMeter]) || !strings.Contains(bank.SetVersion, builtinSetVersion) {
		t.Fatalf("meter fallback %s", bank.SetVersion)
	}
	// 题目只对 model_scope 内的模型可见
	other, _ := LoadBank(ctx, pool, s.Opener, "other-model")
	if len(other.ByKind[enum.QuestionSet]) != len(builtin[enum.QuestionSet]) {
		t.Fatal("scoped question leaked to other model")
	}
	// api 进程（只能解引擎用户 Key 的 Scoped）解不开题目
	if _, err := LoadBank(ctx, pool, nil, f.model); err == nil {
		t.Fatal("nil opener should fail")
	}
	// 停用
	qid := setView.Questions[0].ID
	w = post(map[string]any{"type": "question_status", "question_ids": []string{qid}, "status": "disabled"})
	if w.Code != 200 {
		t.Fatalf("disable %d %s", w.Code, w.Body)
	}
	if w := post(map[string]any{"type": "question_status", "question_ids": []string{ids.Format(ids.Question, ids.New())}, "status": "disabled"}); w.Code != 404 {
		t.Fatalf("unknown question %d", w.Code)
	}
	gw := serve(t, "GET /b", a.baselinesGet, "GET", "/b?model_code="+f.model, nil, asStaff(staff))
	var bl httpx.List[BaselineView]
	if err := json.Unmarshal(gw.Body.Bytes(), &bl); err != nil || bl.Total != 2 || bl.Items[1].TokenizerSampleRefs != 1 || !bl.Items[1].Active || bl.Items[1].CollectedBy == nil {
		t.Fatalf("list baselines %s", gw.Body)
	}
	gw = serve(t, "GET /b", a.baselinesGet, "GET", "/b?type=question_set", nil, asStaff(staff))
	var ql httpx.List[QuestionSetView]
	if err := json.Unmarshal(gw.Body.Bytes(), &ql); err != nil || ql.Total != 1 || ql.Items[0].Disabled != 1 {
		t.Fatalf("list sets %s", gw.Body)
	}
	if gw := serve(t, "GET /b", a.baselinesGet, "GET", "/b?type=x", nil, asStaff(staff)); gw.Code != 400 {
		t.Fatal("bad type")
	}
}

// ---- 例行探针预算、探活、地址复查 ----

func TestProbeDailyBudget(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingListed, nil, nil)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices})
	mustExec(t, pool, `INSERT INTO verification_probe_calls (id, call_id, listing_id, seller_id, purpose, check_code, success, cost_micros)
		VALUES ($1, $2, $3, $4, 2, 'V1', true, 20000000)`, ids.New(), ids.NewRequestID(), f.listingID, f.sellerID)
	if n, err := s.ScheduleSampling(ctx); err != nil || n != 0 {
		t.Fatalf("scheduled over budget: %d %v", n, err)
	}
	// 已排好的例行抽检执行时超预算 → 取消
	id, _ := Start(ctx, pool, StartInput{ListingID: f.listingID, Trigger: enum.TriggerSample, Scope: ScopeMeter})
	runAll(t, s)
	r, _ := getReport(ctx, pool, id)
	if r.State != StateCancelled || derefStr(r.ErrorCode) != "probe_budget" {
		t.Fatalf("budget report %v %v", r.State, r.ErrorCode)
	}
	// 运营手动复验不受日预算限制
	id2, _ := Start(ctx, pool, StartInput{ListingID: f.listingID, Trigger: enum.TriggerManual, Scope: ScopeMeter, RequestedByType: enum.ActorStaff, RequestedBy: 1})
	runAll(t, s)
	if r, _ := getReport(ctx, pool, id2); r.State != StateFinished {
		t.Fatalf("manual %v", r.State)
	}
}

func TestLiveness(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingListed, nil, nil)
	fp := &fakeProber{prices: f.prices, status: 500}
	s, _ := newTestService(t, pool, fp)
	s.OverrideParams = func(p *params) { p.LivenessMinutes = 0 }
	for i := 0; i < 2; i++ {
		if _, err := s.Liveness(ctx); err != nil {
			t.Fatal(err)
		}
		if st, _, _, _ := f.listing(t); st != enum.ListingListed {
			t.Fatalf("paused after %d failures", i+1)
		}
	}
	if _, err := s.Liveness(ctx); err != nil {
		t.Fatal(err)
	}
	if st, reason, _, _ := f.listing(t); st != enum.ListingPaused || reason != enum.PauseUnavailable {
		t.Fatalf("after 3 failures: %d %s", st, reason)
	}
	// 401 立即暂停 upstream_auth；探活调用用正式 deployment（model = 挂牌 ID）
	f2 := newFixture(t, pool, enum.ListingListed, nil, nil)
	mustExec(t, pool, `UPDATE listings SET status = 7 WHERE id = $1`, f.listingID)
	fp.status = 401
	if _, err := s.Liveness(ctx); err != nil {
		t.Fatal(err)
	}
	if st, reason, _, _ := f2.listing(t); st != enum.ListingPaused || reason != enum.PauseUpstreamAuth {
		t.Fatalf("401: %d %s", st, reason)
	}
	if last := fp.calls[len(fp.calls)-1]; last.Model != ids.Format(ids.Listing, f2.listingID) {
		t.Fatalf("liveness model %s", last.Model)
	}
	// 成功一次不暂停；近 5 分钟有成功真实请求的跳过
	f3 := newFixture(t, pool, enum.ListingListed, nil, nil)
	mustExec(t, pool, `UPDATE listings SET status = 7 WHERE id = $1`, f2.listingID)
	fp.status = 0
	before := fp.count()
	if _, err := s.Liveness(ctx); err != nil {
		t.Fatal(err)
	}
	if fp.count() != before+1 {
		t.Fatalf("calls %d", fp.count()-before)
	}
	if st, _, _, _ := f3.listing(t); st != enum.ListingListed {
		t.Fatal("healthy listing paused")
	}
}

type rewriteTransport struct {
	status int
	hits   int
}

func (rt *rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.hits++
	h := http.Header{}
	if rt.status >= 300 && rt.status < 400 {
		h.Set("Location", "http://169.254.169.254/latest/meta-data/")
	}
	return &http.Response{StatusCode: rt.status, Header: h, Body: io.NopCloser(strings.NewReader("{}")), Request: req}, nil
}

func TestAddressRecheck(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingListed, nil, nil)
	s, _ := newTestService(t, pool, &fakeProber{})
	rt := &rewriteTransport{status: 200}
	s.DirectTransport = rt
	if n, err := s.AddressRecheck(ctx); err != nil || n != 1 || rt.hits != 1 {
		t.Fatalf("recheck %d %v hits %d", n, err, rt.hits)
	}
	if st, _, _, _ := f.listing(t); st != enum.ListingListed {
		t.Fatal("ok address paused")
	}
	// 24 小时内不重复
	if n, _ := s.AddressRecheck(ctx); n != 0 {
		t.Fatal("rechecked twice")
	}
	// 上游返回 302 → 暂停 address
	mustExec(t, pool, `UPDATE verification_address_checks SET checked_at = now() - interval '25 hours'`)
	rt.status = 302
	if _, err := s.AddressRecheck(ctx); err != nil {
		t.Fatal(err)
	}
	if st, reason, _, _ := f.listing(t); st != enum.ListingPaused || reason != enum.PauseAddress {
		t.Fatalf("redirect: %d %s", st, reason)
	}
	var result int16
	_ = pool.QueryRow(ctx, `SELECT result FROM verification_address_checks WHERE asset_id = $1`, f.assetID).Scan(&result)
	if result != addrRedirect {
		t.Fatalf("result %d", result)
	}
	// 解析到内网 → 暂停（不发请求）
	f2 := newFixture(t, pool, enum.ListingListed, nil, nil)
	s.Resolver = stubResolver{addrs: []netip.Addr{netip.MustParseAddr("192.168.1.10")}}
	rt.hits = 0
	mustExec(t, pool, `UPDATE verification_address_checks SET checked_at = now()`)
	if _, err := s.AddressRecheck(ctx); err != nil {
		t.Fatal(err)
	}
	if st, reason, _, _ := f2.listing(t); st != enum.ListingPaused || reason != enum.PauseAddress || rt.hits != 0 {
		t.Fatalf("forbidden ip: %d %s hits %d", st, reason, rt.hits)
	}
}

// ---- 卖家自测 ----

func TestSelfTest(t *testing.T) {
	pool := dbtest.New(t)
	f := newFixture(t, pool, enum.ListingListed, nil, nil)
	fp := &fakeProber{prices: f.prices, answer: func(ProbeRequest) string { return "我是测试回答" }}
	s, _ := newTestService(t, pool, fp)
	s.OverrideParams = func(p *params) { p.SelfTestDailyMax = 2 }
	a := &API{S: s, SelfTestWait: 5 * time.Second}
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Millisecond):
				_, _ = s.ProcessSelfTests(context.Background())
			}
		}
	}()
	defer close(stop)
	path := "/l/" + ids.Format(ids.Listing, f.listingID) + "/self-test"
	w := serve(t, "POST /l/{id}/self-test", a.selfTest, "POST", path, map[string]any{"prompt": "你好", "stream": true}, asUser(f.sellerID))
	if w.Code != 200 {
		t.Fatalf("self test %d %s", w.Code, w.Body)
	}
	var v SelfTestView
	_ = json.Unmarshal(w.Body.Bytes(), &v)
	if v.State != "done" || v.Result == nil || !v.Result.OK || v.Result.Output != "我是测试回答" || !v.Stream {
		t.Fatalf("view %+v", v)
	}
	// 自测走正式 deployment、不结算
	if last := fp.calls[len(fp.calls)-1]; last.Model != ids.Format(ids.Listing, f.listingID) {
		t.Fatalf("model %s", last.Model)
	}
	var settle bool
	_ = pool.QueryRow(context.Background(), `SELECT settle FROM verification_probe_calls WHERE purpose = 4`).Scan(&settle)
	if settle {
		t.Fatal("self test must not settle")
	}
	gw := serve(t, "GET /l/{id}/self-tests/{test_id}", a.getSelfTest, "GET", "/l/"+ids.Format(ids.Listing, f.listingID)+"/self-tests/"+v.ID, nil, asUser(f.sellerID))
	if gw.Code != 200 {
		t.Fatalf("get %d", gw.Code)
	}
	if gw := serve(t, "GET /l/{id}/self-tests/{test_id}", a.getSelfTest, "GET", "/l/"+ids.Format(ids.Listing, f.listingID)+"/self-tests/"+v.ID, nil, asUser(ids.New())); gw.Code != 404 {
		t.Fatalf("other user %d", gw.Code)
	}
	if w := serve(t, "POST /l/{id}/self-test", a.selfTest, "POST", path, nil, asUser(f.sellerID)); w.Code != 200 {
		t.Fatalf("second %d", w.Code)
	}
	if w := serve(t, "POST /l/{id}/self-test", a.selfTest, "POST", path, nil, asUser(f.sellerID)); w.Code != 429 {
		t.Fatalf("quota %d", w.Code)
	}
	if w := serve(t, "POST /l/{id}/self-test", a.selfTest, "POST", path, map[string]any{"prompt": strings.Repeat("长", 2001)}, asUser(f.sellerID)); w.Code != 400 {
		t.Fatalf("too long %d", w.Code)
	}
	f2 := newFixture(t, pool, enum.ListingPendingReview, nil, nil)
	if w := serve(t, "POST /l/{id}/self-test", a.selfTest, "POST", "/l/"+ids.Format(ids.Listing, f2.listingID)+"/self-test", nil, asUser(f2.sellerID)); w.Code != 409 {
		t.Fatalf("not listed %d", w.Code)
	}
}

// ---- 进度接口、复用报告、结算侧读取 ----

func TestProgressReuseAndProbeCalls(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingVerifying, nil, nil)
	baselineForFake(t, pool, f.model, 0, 100000)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices})
	a := &API{S: s}
	mustExec(t, pool, `INSERT INTO asset_versions (id, asset_id, version_no, snapshot) VALUES ($1, $2, 1, '{}')`, f.assetID+1, f.assetID)
	mustExec(t, pool, `UPDATE assets SET current_version_id = $2 WHERE id = $1`, f.assetID, f.assetID+1)
	id, _ := StartListingVerification(ctx, pool, f.listingID, 0, f.sellerID)
	path := "/a/" + ids.Format(ids.Asset, f.assetID) + "/verification-progress"
	w := serve(t, "GET /a/{id}/verification-progress", a.progress, "GET", path, nil, asUser(f.sellerID))
	var pr AssetProgress
	_ = json.Unmarshal(w.Body.Bytes(), &pr)
	if w.Code != 200 || !pr.Running || len(pr.Listings) != 1 || pr.Listings[0].Report.State != StateQueued || pr.Listings[0].Report.Progress.Total != 7 || pr.TokenBudget != 200000 {
		t.Fatalf("progress queued %d %s", w.Code, w.Body)
	}
	runAll(t, s)
	w = serve(t, "GET /a/{id}/verification-progress", a.progress, "GET", path, nil, asUser(f.sellerID))
	pr = AssetProgress{}
	_ = json.Unmarshal(w.Body.Bytes(), &pr)
	rep := pr.Listings[0].Report
	if pr.Running || rep.State != StateFinished || rep.Progress.Done != 7 || len(rep.Groups) != 7 || rep.Groups[0].Name != "地址安全" || pr.Listings[0].Status != enum.ListingStatus(enum.ListingPendingReview) {
		t.Fatalf("progress done %s", w.Body)
	}
	if w := serve(t, "GET /a/{id}/verification-progress", a.progress, "GET", path, nil, asUser(ids.New())); w.Code != 404 {
		t.Fatalf("other user %d", w.Code)
	}
	// 资产版本未变：7 天内的报告可复用
	if rid, ok, err := ReusableReport(ctx, pool, f.listingID, f.assetID+1); err != nil || !ok || rid != id {
		t.Fatalf("reuse %d %v %v", rid, ok, err)
	}
	if _, ok, _ := ReusableReport(ctx, pool, f.listingID, f.assetID+2); ok {
		t.Fatal("other version reused")
	}
	// 结算侧按游标读需要结算的探针调用
	calls, err := ProbeCallsAfter(ctx, pool, time.Time{}, 0, 3)
	if err != nil || len(calls) != 3 {
		t.Fatalf("probe calls %d %v", len(calls), err)
	}
	more, _ := ProbeCallsAfter(ctx, pool, calls[2].CreatedAt, calls[2].ID, 1000)
	r, _ := getReport(ctx, pool, id)
	if int32(len(calls)+len(more)) != r.ProbeCalls {
		t.Fatalf("cursor total %d want %d", len(calls)+len(more), r.ProbeCalls)
	}
	badges, err := Badges(ctx, pool, []int64{f.listingID})
	if err != nil || badges[f.listingID].Groups[GroupMetering] != StPass {
		t.Fatalf("badges %+v %v", badges, err)
	}
}
