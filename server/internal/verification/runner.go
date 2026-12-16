package verification

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// errFenced 表示报告已被取消或被别的执行者接手（围栏令牌 attempts 不一致），本次执行放弃，不再写任何结果。
var errFenced = errors.New("verification: 报告已被取消或接手")

// RunQueue 是 verification.run 任务：领取到期的报告、请求或检查验真 deployment、在后台执行。返回本轮开始执行的报告数。
// 执行在后台进行（单次验真可能超过任务调度的超时），并发受 MaxRuns 限制；进程重启后租约到期的报告会被重新领取并从头执行。
func (s *Service) RunQueue(ctx context.Context) (int, error) {
	s.init()
	if s.Prober == nil {
		return 0, errors.New("verification: 当前进程没有探针通道（只有 probe 进程执行验真）")
	}
	p := s.params(ctx)
	var claimed []int64
	var fences []int32
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		claimed, fences = nil, nil
		free := cap(s.sem) - len(s.sem)
		if free <= 0 {
			return nil
		}
		rows, err := tx.Query(ctx, `
			SELECT id, listing_id, state, channel_at FROM verification_reports
			 WHERE (state = $1 AND not_before <= now()) OR (state = $2 AND lease_until < now())
			 ORDER BY not_before LIMIT $3 FOR UPDATE SKIP LOCKED`, StateQueued, StateRunning, free*2)
		if err != nil {
			return err
		}
		type cand struct {
			id, listing int64
			state       State
			channelAt   *time.Time
		}
		var cands []cand
		for rows.Next() {
			var c cand
			if err := rows.Scan(&c.id, &c.listing, &c.state, &c.channelAt); err != nil {
				rows.Close()
				return err
			}
			cands = append(cands, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, c := range cands {
			if len(claimed) >= free {
				break
			}
			if c.state == StateQueued {
				if c.channelAt == nil {
					if err := s.Channel.Request(ctx, tx, c.listing, c.id); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, `UPDATE verification_reports SET channel_at = now(), not_before = now() + interval '2 seconds' WHERE id = $1`, c.id); err != nil {
						return err
					}
					// 通道可能已经就绪（测试替身）：继续往下看状态
					now := s.now()
					c.channelAt = &now
				}
				st, err := s.Channel.Status(ctx, tx, c.listing, c.id)
				if err != nil {
					return err
				}
				switch st {
				case ChannelPending:
					if time.Since(*c.channelAt) > time.Duration(p.ChannelWaitMinutes)*time.Minute {
						if err := s.failChannel(ctx, tx, c.id, c.listing); err != nil {
							return err
						}
					} else if _, err := tx.Exec(ctx, `UPDATE verification_reports SET not_before = now() + interval '3 seconds' WHERE id = $1`, c.id); err != nil {
						return err
					}
					continue
				case ChannelFailed:
					if err := s.failChannel(ctx, tx, c.id, c.listing); err != nil {
						return err
					}
					continue
				}
			}
			var fence int32
			if err := tx.QueryRow(ctx, `
				UPDATE verification_reports SET state = $2, attempts = attempts + 1, lease_until = now() + $3::interval,
				       started_at = now(), items = $4, probe_calls = 0, tokens_used = 0, cost_amount = 0, updated_at = now()
				 WHERE id = $1 RETURNING attempts`, c.id, StateRunning, fmt.Sprintf("%d seconds", int(s.LeaseFor.Seconds())), []byte(`{}`)).Scan(&fence); err != nil {
				return err
			}
			claimed = append(claimed, c.id)
			fences = append(fences, fence)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	for i, id := range claimed {
		s.dispatch(id, fences[i])
	}
	return len(claimed), nil
}

// failChannel：验真 deployment 注册失败或超时，报告记出错（不出结论、不改挂牌状态），删除可能残留的验真 deployment。
func (s *Service) failChannel(ctx context.Context, tx pgx.Tx, id, listing int64) error {
	if _, err := tx.Exec(ctx, `UPDATE verification_reports SET state = $2, error_code = $3, finished_at = now(), updated_at = now() WHERE id = $1`,
		id, StateError, ReasonChannel); err != nil {
		return err
	}
	s.Log.Error("verification: 验真通道不可用，报告记出错", "report", ids.Format(ids.VerifyReport, id), "listing", ids.Format(ids.Listing, listing))
	return s.Channel.Release(ctx, tx, listing, id)
}

func (s *Service) dispatch(id int64, fence int32) {
	s.mu.Lock()
	if s.inflight[id] {
		s.mu.Unlock()
		return
	}
	s.inflight[id] = true
	s.mu.Unlock()
	s.sem <- struct{}{}
	s.wg.Add(1)
	go func() {
		defer func() {
			<-s.sem
			s.mu.Lock()
			delete(s.inflight, id)
			s.mu.Unlock()
			s.wg.Done()
			if p := recover(); p != nil {
				s.Log.Error("verification: 执行 panic", "report", ids.Format(ids.VerifyReport, id), "panic", p)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), s.RunTimeout)
		defer cancel()
		if err := s.Execute(ctx, id, fence); err != nil && !errors.Is(err, errFenced) {
			s.Log.Error("verification: 执行失败", "report", ids.Format(ids.VerifyReport, id), "err", err)
		}
	}()
}

func purposeFor(rep *reportRow) int16 {
	switch {
	case rep.Trigger == enum.TriggerListing || rep.Trigger == enum.TriggerChange:
		return PurposeListing
	case rep.Trigger == enum.TriggerSample && rep.RequestedByType == enum.ActorSystem && rep.RetestOf == nil:
		return PurposeSampling
	default:
		return PurposeManual
	}
}

// Execute 执行一份已领取（state=running）的报告。fence 是领取时的 attempts。
func (s *Service) Execute(ctx context.Context, id int64, fence int32) error {
	s.init()
	rep, err := getReport(ctx, s.DB, id)
	if err != nil {
		return err
	}
	if rep.State != StateRunning || rep.Attempts != fence {
		return errFenced
	}
	if current, err := s.recoveryCurrent(ctx, s.DB, rep, false); err != nil {
		return err
	} else if !current {
		return s.cancelRecovery(ctx, rep)
	}
	l, err := loadListingFor(ctx, s.DB, rep.ListingID, rep.AssetVersionID)
	if err != nil {
		return err
	}
	p := s.params(ctx)
	r := &run{s: s, p: p, rep: rep, l: l, fence: fence, used: map[string]bool{}, purpose: purposeFor(rep),
		model: engine.VerifyModelName(l.PublicID())}
	if rep.Trigger == enum.TriggerSample && r.purpose == PurposeSampling {
		spent, err := routineSpendToday(ctx, s.DB, l.ID, s.now())
		if err != nil {
			return err
		}
		if int64(spent) >= p.ProbeDailyBudget {
			return s.cancelBudget(ctx, rep, l, spent)
		}
	}
	if r.base, err = LoadBaseline(ctx, s.DB, l.ModelCode); err != nil {
		return err
	}
	if r.bank, err = LoadBank(ctx, s.DB, s.Opener, l.ModelCode); err != nil {
		return err
	}
	official := l.SourceTag == enum.SourceOfficial
	weeklyLC := rep.Scope == ScopeIdentity && s.needWeeklyLongContext(ctx, l.ID)
	checks := scopeChecks(rep.Scope, official, weeklyLC)
	if embedKind(l.ModelKind) {
		checks = embedScopeChecks(rep.Scope) // 向量、重排只跑连通、结构、维度一致、计量（embed.go）
	}
	r.planned = map[string]bool{}
	for _, c := range checks {
		r.planned[c] = true
	}
	r.items = newItems(groupsOf(checks), official)
	if err := r.persist(ctx, nil); err != nil {
		return err
	}
	start := time.Now()
	if err := r.execute(ctx); err != nil {
		return err
	}
	return s.finalize(ctx, r, time.Since(start))
}

func (s *Service) needWeeklyLongContext(ctx context.Context, listingID int64) bool {
	var n int
	_ = s.DB.QueryRow(ctx, `SELECT count(*) FROM verification_reports WHERE listing_id = $1 AND state = $2
		AND created_at > now() - interval '7 days' AND items -> 'groups' -> 'long_context' ->> 'status' IN ('pass', 'fail')`,
		listingID, StateFinished).Scan(&n)
	return n == 0
}

// cancelBudget：例行抽检超出当日探针预算，取消并告警。
func (s *Service) cancelBudget(ctx context.Context, rep *reportRow, l *listingCtx, spent money.Micros) error {
	return db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE verification_reports SET state = $2, error_code = $3, finished_at = now(), updated_at = now()
			WHERE id = $1 AND state = $4 AND attempts = $5`, rep.ID, StateCancelled, "probe_budget", StateRunning, rep.Attempts)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errFenced
		}
		if err := s.Channel.Release(ctx, tx, l.ID, rep.ID); err != nil {
			return err
		}
		return currentHooks().RaiseRisk(ctx, tx, RiskEvent{RuleCode: "probe_budget_exceeded", ListingID: l.ID, Action: enum.RiskAlert,
			Evidence: map[string]any{"spent_micros": int64(spent), "report_id": ids.Format(ids.VerifyReport, rep.ID)}})
	})
}

// persist 写进度（逐组）。围栏：state=running 且 attempts 未变，否则返回 errFenced。
func (r *run) persist(ctx context.Context, g *Group) error {
	r.mu.Lock()
	items, _ := json.Marshal(r.items)
	calls, tokens, cost := r.calls, r.tokens, r.cost
	r.mu.Unlock()
	tag, err := r.s.DB.Exec(ctx, `
		UPDATE verification_reports SET items = $3, probe_calls = $4, tokens_used = $5, cost_amount = $6,
		       lease_until = now() + $7::interval, updated_at = now()
		 WHERE id = $1 AND attempts = $2 AND state = $8`,
		r.rep.ID, r.fence, items, calls, tokens, int64(cost), fmt.Sprintf("%d seconds", int(r.s.LeaseFor.Seconds())), StateRunning)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errFenced
	}
	return nil
}

// startGroup / endGroup 维护组状态与耗时。
func (r *run) startGroup(g Group) {
	now := time.Now().UTC()
	r.mu.Lock()
	gr := r.items.Groups[g]
	if gr.Status == StPending {
		gr.Status = StRunning
		gr.StartedAt = &now
	}
	r.mu.Unlock()
}

func (r *run) addCheck(cr CheckResult) {
	g := checkGroup[cr.Code]
	r.mu.Lock()
	gr := r.items.Groups[g]
	gr.Checks = append(gr.Checks, cr)
	if cr.Status == StFail {
		r.failures = append(r.failures, failure{Check: cr.Code, Reason: cr.Reason})
	}
	r.mu.Unlock()
}

func groupStatus(cs []CheckResult) (Status, string) {
	st, reason := StSkipped, ""
	for _, c := range cs {
		switch c.Status {
		case StFail:
			return StFail, c.Reason
		case StGray:
			st, reason = StGray, c.Reason
		case StPass, StInfo:
			if st == StSkipped {
				st = StPass
			}
		}
	}
	if st == StSkipped && len(cs) > 0 {
		reason = cs[0].Reason
	}
	return st, reason
}

func (r *run) endGroup(ctx context.Context, g Group) error {
	now := time.Now().UTC()
	r.mu.Lock()
	gr := r.items.Groups[g]
	if gr.Status == StRunning || gr.Status == StPending {
		gr.Status, gr.Reason = groupStatus(gr.Checks)
		gr.FinishedAt = &now
		if gr.StartedAt != nil {
			gr.DurationMs = now.Sub(*gr.StartedAt).Milliseconds()
		}
		gr.Summary = summarize(g, gr)
	}
	r.mu.Unlock()
	return r.persist(ctx, &g)
}

// skipRest 把还没执行的组标为「前置项失败，未执行」。
func (r *run) skipRest(reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, g := range Groups {
		gr := r.items.Groups[g]
		if gr.Status == StPending || gr.Status == StRunning {
			gr.Status, gr.Reason = StSkipped, reason
			gr.Summary = summarize(g, gr)
		}
	}
}

func (r *run) groupRunning(g Group) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.items.Groups[g].Status == StRunning
}

func (r *run) groupFailed(g Group) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.items.Groups[g].Status == StFail
}

// execute 按组执行。连通性失败后其余组不再执行（节省探针费用）。
func (r *run) execute(ctx context.Context) error {
	if embedKind(r.l.ModelKind) {
		return r.executeEmbed(ctx)
	}
	step := func(g Group, fns ...func() CheckResult) error {
		if !r.items.containsPlanned(g) {
			return nil
		}
		r.startGroup(g)
		if err := r.persist(ctx, &g); err != nil {
			return err
		}
		for _, f := range fns {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			r.addCheck(f())
		}
		return r.endGroup(ctx, g)
	}
	pl := r.planned
	if pl[CheckAddress] {
		if err := step(GroupAddress, func() CheckResult { return r.checkAddress(ctx) }); err != nil {
			return err
		}
		if r.groupFailed(GroupAddress) {
			r.skipRest(ReasonPrereqFailed)
			return nil
		}
	}
	var connect []func() CheckResult
	if pl[CheckNonStream] {
		connect = append(connect, func() CheckResult { return r.checkNonStream(ctx) })
	}
	if pl[CheckRateLimit] && r.items.containsPlanned(GroupConnect) {
		// 限速测试排在最后跑：连通性组在它跑完之前保持「检测中」，进度不提前算完（否则显示 7/7 后还要等限速测试）
		if err := r.connectDeferred(ctx, connect); err != nil {
			return err
		}
	} else if err := step(GroupConnect, connect...); err != nil {
		return err
	}
	if r.groupFailed(GroupConnect) || r.channelBroken() {
		// 限速测试延后时连通性组可能还在「检测中」：先按已跑的检测项结束本组，免得被 skipRest 标成「未执行」
		if r.groupRunning(GroupConnect) {
			if err := r.endGroup(ctx, GroupConnect); err != nil {
				return err
			}
		}
		r.skipRest(ReasonPrereqFailed)
		return nil
	}
	var stream []func() CheckResult
	if pl[CheckStream] {
		stream = append(stream, func() CheckResult { return r.checkStream(ctx) })
	}
	if pl[CheckLatency] {
		stream = append(stream, func() CheckResult { return r.checkLatency(ctx) })
	}
	if err := step(GroupStream, stream...); err != nil {
		return err
	}
	if pl[CheckOverhead] {
		// M1：V17 在流式组结束后立即算出附加量（V4/V5/V7 与之后的探针扣减都用它），结果项放到计量组展示
		cr := r.checkOverhead(ctx)
		r.ovCheck = &cr
	}
	if pl[CheckFeatures] {
		if err := step(GroupCapability, func() CheckResult { return r.checkFeatures(ctx) }); err != nil {
			return err
		}
	}
	if pl[CheckLongCtx] {
		if err := step(GroupLongContext, func() CheckResult { return r.checkLongContext(ctx) }); err != nil {
			return err
		}
	}
	if err := r.identity(ctx); err != nil {
		return err
	}
	var meter []func() CheckResult
	if r.ovCheck != nil {
		meter = append(meter, func() CheckResult { return *r.ovCheck })
	}
	if pl[CheckRespID] {
		meter = append(meter, func() CheckResult { return r.checkRespID(ctx) })
	}
	if pl[CheckEngineCost] {
		meter = append(meter, func() CheckResult { return r.checkEngineCost(ctx) })
	}
	if pl[CheckMeter] {
		meter = append(meter, func() CheckResult { return r.checkMeter(ctx) })
	}
	if err := step(GroupMetering, meter...); err != nil {
		return err
	}
	r.attachOverheadOther()
	// 限速探测放在最后：它最耗时，且会让上游进入冷却影响其他项
	if pl[CheckRateLimit] {
		r.mu.Lock()
		gr := r.items.Groups[GroupConnect]
		gr.Status = StRunning
		gr.Summary = fmt.Sprintf("限速测试进行中（约 %d 秒）", max(r.p.RateProbeSeconds, 1))
		r.mu.Unlock()
		g := GroupConnect
		if err := r.persist(ctx, &g); err != nil {
			return err
		}
		r.addCheck(r.checkRateLimit(ctx))
		if err := r.endGroup(ctx, GroupConnect); err != nil {
			return err
		}
	}
	return nil
}

// connectDeferred 跑连通性组除限速以外的检测项。已失败则照常结束本组（后续组跳过）；
// 否则本组保持「检测中」，摘要说明限速测试排在最后，由 execute 末尾的限速测试结束本组。
func (r *run) connectDeferred(ctx context.Context, fns []func() CheckResult) error {
	g := GroupConnect
	r.startGroup(g)
	if err := r.persist(ctx, &g); err != nil {
		return err
	}
	for _, f := range fns {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.addCheck(f())
	}
	r.mu.Lock()
	gr := r.items.Groups[g]
	st, _ := groupStatus(gr.Checks)
	if st != StFail {
		gr.Summary = "基础调用已通过，限速测试排在最后进行"
	}
	r.mu.Unlock()
	if st == StFail {
		return r.endGroup(ctx, g)
	}
	return r.persist(ctx, &g)
}

func (it *Items) containsPlanned(g Group) bool {
	for _, p := range it.Planned {
		if p == g {
			return true
		}
	}
	return false
}

// channelBroken：首个调用就返回「验真通道不可用」（平台侧），不应判卖家失败。
func (r *run) channelBroken() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, f := range r.failures {
		if f.Reason == ReasonChannel {
			return true
		}
	}
	return false
}

// identity 跑模型身份组：任一项灰区即换题加测一轮；加测后仍有灰区、或首轮就有两项及以上灰区的，带灰区标记。
// 例行指纹抽检（scope=identity）不在本次加测，由抽检调度在 2 小时内另起一份加测报告。
func (r *run) identity(ctx context.Context) error {
	if !r.items.containsPlanned(GroupIdentity) {
		return nil
	}
	g := GroupIdentity
	r.startGroup(g)
	if err := r.persist(ctx, &g); err != nil {
		return err
	}
	first := r.identityRound(ctx, false)
	final := first
	retested := false
	if n := grayCount(first); n == 1 && r.rep.Scope != ScopeIdentity && r.rep.Scope != ScopeOfficialToken {
		final = r.identityRound(ctx, true)
		retested = true
		// 能力抽测（V18）只在第一轮跑：把第一轮的结果带到最终结果里
		for _, c := range first {
			if c.Code == CheckCapability {
				final = append(final, c)
			}
		}
	}
	r.mu.Lock()
	gr := r.items.Groups[g]
	gr.Retested = retested
	if retested {
		gr.Round1 = first
	}
	r.mu.Unlock()
	for _, c := range final {
		r.addCheck(c)
	}
	r.mu.Lock()
	r.identityFinal = final
	r.mu.Unlock()
	return r.endGroup(ctx, g)
}

// verdictOf 汇总结论：任一组失败 → 失败；否则模型身份组灰区 → 灰区；否则通过。
func (r *run) verdictOf() (int16, bool, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, g := range Groups {
		if r.items.Groups[g].Status == StFail {
			return enum.VerdictFail, false, r.items.Groups[g].Reason
		}
	}
	if r.items.Groups[GroupIdentity].Status == StGray {
		// 采集模式下只有 V5 采集项灰区才算「首个上架采集」；身份组其他检查也灰区的是真正的身份灰区（不能被采集原因盖住，
		// 否则首个上架基线自动启用会把可疑的上游当成基线来源）
		if r.collectMode() && collectOnlyGray(r.identityFinal) {
			return enum.VerdictGray, true, ReasonFirstListing
		}
		return enum.VerdictGray, true, ReasonIdentity
	}
	return enum.VerdictPass, false, ""
}

// finalize 写结论并让挂牌状态落地（同一事务；围栏不符时整体放弃）。
func (s *Service) finalize(ctx context.Context, r *run, dur time.Duration) error {
	if r.channelBroken() {
		// 平台侧原因：不出结论，记出错，稍后由运营或抽检重新发起
		return db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `UPDATE verification_reports SET state = $3, error_code = $4, finished_at = now(), duration_ms = $5, updated_at = now()
				WHERE id = $1 AND attempts = $2 AND state = $6`, r.rep.ID, r.fence, StateError, ReasonChannel, dur.Milliseconds(), StateRunning)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return errFenced
			}
			return s.Channel.Release(ctx, tx, r.l.ID, r.rep.ID)
		})
	}
	verdict, gray, reason := r.verdictOf()
	score := suspicion(r.identityFinal, r.p.FingerprintWeights)
	var ttft, tpsv []float64
	for _, x := range r.stream {
		if x.OK {
			ttft = append(ttft, float64(x.TTFT.Milliseconds()))
			if t := tps(x); t > 0 {
				tpsv = append(tpsv, t)
			}
		}
	}
	evKey := s.writeEvidence(ctx, r)
	r.mu.Lock()
	items, _ := json.Marshal(r.items)
	calls, tokens, cost := r.calls, r.tokens, r.cost
	failures := append([]failure(nil), r.failures...)
	r.mu.Unlock()
	baseVer := any(nil)
	if r.base != nil {
		baseVer = r.base.Version
	}
	var errCode any
	if reason != "" {
		errCode = reason
	}
	changed := false
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		changed = false
		tag, err := tx.Exec(ctx, `
			UPDATE verification_reports SET state = $3, verdict = $4, gray_flag = $5, suspicion_score = $6, items = $7, question_set_version = $8,
			       baseline_version = $9, evidence_key = $10, ttft_ms = $11, tokens_per_sec = $12, duration_ms = $13, probe_calls = $14,
			       tokens_used = $15, cost_amount = $16, error_code = $17, finished_at = now(), lease_until = NULL, updated_at = now()
			 WHERE id = $1 AND attempts = $2 AND state = $18`,
			r.rep.ID, r.fence, StateFinished, verdict, gray, score, items, r.bank.SetVersion, baseVer, evKey,
			nullInt(percentile(ttft, 0.5)), nullInt(percentile(tpsv, 0.5)), dur.Milliseconds(), calls, tokens, int64(cost), errCode, StateRunning)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errFenced
		}
		if err := s.Channel.Release(ctx, tx, r.l.ID, r.rep.ID); err != nil {
			return err
		}
		if current, err := s.recoveryCurrent(ctx, tx, r.rep, true); err != nil {
			return err
		} else if !current {
			_, err := tx.Exec(ctx, `UPDATE verification_reports SET state=$2,error_code='superseded',verdict=NULL WHERE id=$1`, r.rep.ID, StateCancelled)
			return err
		}
		// 附加提示词写回在结论落地之前（ApplyPendingChange 经 AfterVerdict 读本报告的 overhead_tokens）
		if err := s.writeOverhead(ctx, tx, r); err != nil {
			return err
		}
		// 首个上架采集：登记候选基线（不设为当前，人工通过时启用）
		if err := s.writeFirstListingBaseline(ctx, tx, r); err != nil {
			return err
		}
		r.mu.Lock()
		ov := r.ovResult
		r.mu.Unlock()
		r.mu.Lock()
		identityPass := r.items.Groups[GroupIdentity].Status == StPass
		r.mu.Unlock()
		changed, err = s.applyOutcome(ctx, tx, r.rep, verdict, gray, reason, failures, ov, identityPass)
		if err != nil {
			return err
		}
		// V8 实测的能力结论写回 cap_*；取值有变化时同样即时重算行情（报价表能力标记）
		capsChanged, err := s.writeCaps(ctx, tx, r, verdict)
		changed = changed || capsChanged
		return err
	})
	if err == nil && changed {
		s.refreshMarket(ctx, r.l.ModelCode)
	}
	return err
}

// refreshMarket 在挂牌进出「在售」后即时重算该模型行情（market 的请求）；失败只记日志。
func (s *Service) refreshMarket(ctx context.Context, modelCode string) {
	if s.RefreshModel == nil {
		return
	}
	if err := s.RefreshModel(ctx, modelCode); err != nil {
		s.Log.Warn("verification: 行情即时重算失败", "model", modelCode, "err", err)
	}
}

func nullInt(v float64) any {
	if v <= 0 {
		return nil
	}
	return int64(math.Round(v))
}

// writeEvidence 把探针自己的题目与回答写进证据包（对象存储），返回键；失败只记日志。
func (s *Service) writeEvidence(ctx context.Context, r *run) any {
	if s.Storage == nil {
		return nil
	}
	r.mu.Lock()
	b, err := json.Marshal(map[string]any{"report_id": ids.Format(ids.VerifyReport, r.rep.ID), "listing_id": r.l.PublicID(),
		"question_set_version": r.bank.SetVersion, "calls": r.evid})
	r.mu.Unlock()
	if err != nil {
		return nil
	}
	key := "verification/evidence/" + ids.Format(ids.VerifyReport, r.rep.ID) + ".json"
	if _, err := s.Storage.Put(ctx, key, bytes.NewReader(b), 32<<20); err != nil {
		s.Log.Warn("verification: 证据包写入失败", "report", ids.Format(ids.VerifyReport, r.rep.ID), "err", err)
		return nil
	}
	return key
}

// ---- 结论落地 ----

// autoResumeReasons 是重新验真通过后自动恢复的系统暂停原因（「因连通失败被系统暂停的挂牌通过后自动恢复」）；
// metering、reconcile 及运营暂停通过后仍需运营解除（02 第 3 节 PAUSED → LISTED）。
// fingerprint、overhead 也能由系统重测恢复，但恢复条件更严（连续两次全量通过且间隔 2 小时 / 附加量回到正常范围或卖家承担且稳定），
// 不在这张表里——由 review_pause.go 判定后单独设置 Resume，例外转人工。
var autoResumeReasons = map[string]bool{enum.PauseUnavailable: true, enum.PauseUpstreamAuth: true, enum.PauseLowSuccess: true, enum.PauseAddress: true, enum.PauseIdle: true}

// effect 是一次结论对挂牌的影响（纯函数 decideEffect 的输出，便于单测）。
type effect struct {
	NewStatus    int16  // 0 不改
	Pause        string // 非空：系统暂停，pause_reason
	Resume       bool
	VerifyStatus int16 // -1 不改
	LastVerified bool
	Retest       bool   // 抽检首轮灰区：2 小时内换题加测
	Risk         string // 风控事件 rule_code
	Notice       string
}

// decideEffect 按 02 第 3 节状态机、5.3 自动处置决定结论的影响。
func decideEffect(rep *reportRow, listingStatus int16, pauseReason string, pausedBy int16, verdict int16, gray bool, failures []failure, retestOfGray bool) effect {
	e := effect{VerifyStatus: -1}
	if rep.Trigger == enum.TriggerChange {
		// 变更验真（换 Key、改配置）：挂牌保持原状态，通过与否由 asset 决定是否切换版本（AfterVerdict）
		return e
	}
	switch listingStatus {
	case enum.ListingVerifying:
		switch verdict {
		case enum.VerdictFail:
			e.NewStatus, e.Notice = enum.ListingRejected, "verification_rejected"
		case enum.VerdictGray:
			e.NewStatus, e.VerifyStatus, e.Notice = enum.ListingPendingReview, enum.VerifyRechecking, "verification_gray"
		default:
			e.NewStatus, e.VerifyStatus, e.LastVerified, e.Notice = enum.ListingPendingReview, enum.VerifyVerified, true, "verification_passed"
		}
	case enum.ListingPendingReview:
		switch verdict {
		case enum.VerdictPass:
			e.VerifyStatus, e.LastVerified = enum.VerifyVerified, true
		case enum.VerdictGray:
			e.VerifyStatus = enum.VerifyRechecking
		}
	case enum.ListingListed:
		switch verdict {
		case enum.VerdictPass:
			e.VerifyStatus, e.LastVerified = enum.VerifyVerified, true
		case enum.VerdictGray:
			// 例行指纹抽检首轮灰区 → 复验中，2 小时内加测；加测仍灰区（或全量复验加测后仍灰区）→ 暂停转人工
			if rep.Scope == ScopeIdentity && !retestOfGray {
				e.VerifyStatus, e.Retest = enum.VerifyRechecking, true
			} else {
				e.Pause, e.Risk, e.Notice = enum.PauseFingerprint, "fingerprint_gray", "listing_paused"
			}
		case enum.VerdictFail:
			e.Pause, e.Risk = pauseFor(rep, failures)
			if e.Pause != "" {
				e.Notice = "listing_paused"
			} else {
				e.Notice = "verification_failed"
			}
		}
	case enum.ListingPaused:
		switch verdict {
		case enum.VerdictPass:
			e.LastVerified = true
			// 系统自动重测（note = AutoRetestNote）与卖家、运营发起的重测同一套恢复条件
			if pausedBy == enum.PausedBySystem && autoResumeReasons[pauseReason] && (rep.RequestedByType != enum.ActorSystem || isAutoRetest(rep)) {
				e.Resume, e.Notice = true, "listing_resumed"
			}
		}
	}
	return e
}

// pauseFor 把在售挂牌的失败项映射到暂停原因。只有能明确归因的才暂停；
// 例行抽检里一次性的连通失败不暂停（交给探活的「连续 3 次」规则）。
func pauseFor(rep *reportRow, failures []failure) (reason, risk string) {
	sampling := rep.Trigger == enum.TriggerSample
	for _, f := range failures {
		switch {
		case f.Check == CheckMeter && f.Reason == ReasonUsageInflated:
			return enum.PauseReconcile, "probe_usage_inflated"
		case f.Check == CheckRespID && f.Reason == ReasonDuplicateID:
			return enum.PauseReconcile, "probe_duplicate_response_id"
		case f.Check == CheckOverhead && f.Reason == ReasonOverheadIncreased:
			// 附加量明显变大：暂停，运营复核后解除（解除时基线 = 生效值 = 最近实测）
			return enum.PauseOverhead, RuleOverheadIncreased
		case f.Check == CheckAddress && (f.Reason == ReasonForbiddenIP || f.Reason == ReasonInvalidAddress || f.Reason == ReasonRedirect ||
			f.Reason == ReasonProxyForbidden || f.Reason == ReasonProxyInvalid):
			return enum.PauseAddress, "address_unsafe"
		case f.Reason == ReasonAuth || f.Reason == ReasonPayment:
			return enum.PauseUpstreamAuth, ""
		}
	}
	for _, f := range failures {
		switch f.Reason {
		case ReasonUnreachable, ReasonTimeout, ReasonUpstream, ReasonModelNotFound, ReasonTLS, ReasonProxyUnresolved,
			ReasonProxyAuth, ReasonProxyUnreachable, ReasonProxyRefused: // 代理失败与原来归为 upstream_error 时同样处理（不改暂停口径）
			if !sampling {
				return enum.PauseUnavailable, ""
			}
		case ReasonCostMismatch:
			return "", "engine_cost_mismatch" // 平台侧配置问题：告警运营，不暂停卖家
		}
	}
	if len(failures) > 0 {
		return "", "verification_failed_listed"
	}
	return "", ""
}

// applyOutcome 让结论落地；返回挂牌是否进出了「在售」（需要重算行情）。
// ov 是本次 V17 的结果（附加量暂停时站内信与风控证据带上前后数值）。
func (s *Service) applyOutcome(ctx context.Context, tx pgx.Tx, rep *reportRow, verdict int16, gray bool, reason string, failures []failure, ov overheadResult, identityPass bool) (bool, error) {
	var status, pausedBy int16
	var pauseReason string
	var sellerID int64
	if err := tx.QueryRow(ctx, `SELECT status, COALESCE(paused_by, 0), COALESCE(pause_reason, ''), seller_id FROM listings WHERE id = $1 FOR UPDATE`,
		rep.ListingID).Scan(&status, &pausedBy, &pauseReason, &sellerID); err != nil {
		return false, err
	}
	retestOfGray := false
	if rep.RetestOf != nil {
		var v *int16
		if err := tx.QueryRow(ctx, `SELECT verdict FROM verification_reports WHERE id = $1`, *rep.RetestOf).Scan(&v); err != nil {
			return false, err
		}
		retestOfGray = v != nil && *v == enum.VerdictGray
	}
	e := decideEffect(rep, status, pauseReason, pausedBy, verdict, gray, failures, retestOfGray)
	// 指纹、附加量暂停的全量重测按 review_pause.go 的条件自动恢复，例外转人工
	var rp reviewPauseOutcome
	if status == enum.ListingPaused && pausedBy == enum.PausedBySystem && rep.Scope == ScopeFull && rep.Trigger != enum.TriggerChange &&
		(pauseReason == enum.PauseFingerprint || pauseReason == enum.PauseOverhead) {
		var err error
		if rp, err = s.reviewPauseRetest(ctx, tx, rep, pauseReason, verdict, failures, identityPass); err != nil {
			return false, err
		}
		if rp.human != "" {
			if _, err := tx.Exec(ctx, `DELETE FROM listing_auto_retests t USING listings l
				WHERE t.listing_id=l.id AND l.id=$1 AND (t.paused_at IS DISTINCT FROM l.paused_at OR t.pause_reason IS DISTINCT FROM l.pause_reason)`, rep.ListingID); err != nil {
				return false, err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO listing_auto_retests (listing_id, paused_at, pause_reason, human_reason, updated_at)
				SELECT id, paused_at, pause_reason, $2, $3 FROM listings WHERE id = $1 AND paused_at IS NOT NULL
				ON CONFLICT (listing_id) DO UPDATE SET human_reason = COALESCE(listing_auto_retests.human_reason, EXCLUDED.human_reason), next_at = NULL,
				  updated_at = EXCLUDED.updated_at`, rep.ListingID, rp.human, s.now()); err != nil {
				return false, err
			}
		}
		if rp.resume {
			e.Resume, e.Notice = true, "listing_resumed"
		}
	}
	h := currentHooks()
	newStatus := status
	if e.NewStatus != 0 {
		if _, err := tx.Exec(ctx, `UPDATE listings SET status = $2, updated_at = now() WHERE id = $1 AND status = $3`, rep.ListingID, e.NewStatus, status); err != nil {
			return false, err
		}
		newStatus = e.NewStatus
		if err := audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "listing.verification_result", ObjectType: "listing",
			ObjectID: ids.Format(ids.Listing, rep.ListingID), Before: map[string]any{"status": enum.ListingStatus(status)},
			After: map[string]any{"status": enum.ListingStatus(e.NewStatus), "report_id": ids.Format(ids.VerifyReport, rep.ID), "verdict": enum.Verdict(verdict)}}); err != nil {
			return false, err
		}
	}
	if e.VerifyStatus >= 0 {
		if _, err := tx.Exec(ctx, `UPDATE listings SET verify_status = $2, updated_at = now() WHERE id = $1`, rep.ListingID, e.VerifyStatus); err != nil {
			return false, err
		}
	}
	if e.LastVerified {
		if _, err := tx.Exec(ctx, `UPDATE listings SET last_verified_at = now(), last_report_id = $2, updated_at = now() WHERE id = $1`, rep.ListingID, rep.ID); err != nil {
			return false, err
		}
	}
	if e.Pause != "" {
		ok, err := h.PauseListing(ctx, tx, rep.ListingID, e.Pause)
		if err != nil {
			return false, err
		}
		if ok {
			newStatus = enum.ListingPaused
		}
	}
	if e.Resume {
		ok, err := h.ResumeListing(ctx, tx, rep.ListingID)
		if err != nil {
			return false, err
		}
		if ok {
			newStatus = enum.ListingListed
			if rp.resume {
				if err := s.afterReviewPauseResume(ctx, tx, rep, sellerID, pauseReason, rp); err != nil {
					return false, err
				}
			} else if isAutoRetest(rep) {
				if err := s.recordAutoResume(ctx, tx, rep, sellerID, pauseReason); err != nil {
					return false, err
				}
			}
		} else {
			e.Notice = "" // 没恢复（卖家冻结等）不发「已恢复」
		}
	}
	if e.Retest {
		p := s.params(ctx)
		delay := time.Duration(10+rand.IntN(int(max(p.RetestMaxMinutes-10, 1)))) * time.Minute
		if _, err := Start(ctx, tx, StartInput{ListingID: rep.ListingID, Trigger: enum.TriggerSample, Scope: ScopeIdentity,
			NotBefore: s.now().Add(delay), RetestOf: rep.ID}); err != nil && !errors.Is(err, ErrActive) {
			return false, err
		}
	}
	if e.Risk != "" {
		ev := map[string]any{"report_id": ids.Format(ids.VerifyReport, rep.ID), "verdict": enum.Verdict(verdict), "reason": reason}
		if e.Pause == enum.PauseOverhead {
			ev["overhead_last_tokens"] = ov.Tokens
			if ov.Baseline != nil {
				ev["overhead_baseline_tokens"] = *ov.Baseline
			}
		}
		action := int16(enum.RiskAlert)
		if e.Pause != "" {
			action = enum.RiskPauseListing
		}
		if err := h.RaiseRisk(ctx, tx, RiskEvent{RuleCode: e.Risk, ListingID: rep.ListingID, Action: action, Evidence: ev}); err != nil {
			return false, err
		}
	}
	if e.Notice != "" {
		n := noticeFor(e.Notice, sellerID, rep, reason, e.Pause)
		if e.Notice == "listing_resumed" && isAutoRetest(rep) {
			n.Body = "挂牌 " + ids.Format(ids.Listing, rep.ListingID) + " 已由系统自动重测通过，恢复上架（暂停原因：" + pauseReasonText(pauseReason) + "）。"
		}
		if e.Notice == "listing_resumed" && rp.resume {
			n.Body = "挂牌 " + ids.Format(ids.Listing, rep.ListingID) + " 暂停后的重测已通过，系统已恢复上架（暂停原因：" + pauseReasonText(pauseReason) + "）。"
			switch {
			case rp.acceptOverhead:
				n.Body += "附加提示词按最近实测值更新（附加量由你承担，买家不为附加量付费）。"
			case pauseReason == enum.PauseFingerprint:
				n.Body += fmt.Sprintf("之后 %d 天平台会加密抽检。", afterResumeWatchDays)
			}
		}
		if e.Pause == enum.PauseOverhead {
			n.Title, n.Body = "挂牌已暂停：附加提示词明显变大", overheadPauseBody(ids.Format(ids.Listing, rep.ListingID), ov)
		}
		if err := h.Notify(ctx, tx, n); err != nil {
			return false, err
		}
	}
	changed := (status == enum.ListingListed) != (newStatus == enum.ListingListed)
	return changed, h.AfterVerdict(ctx, tx, Outcome{ReportID: rep.ID, ListingID: rep.ListingID, SellerID: sellerID, AssetVersionID: rep.AssetVersionID,
		Trigger: rep.Trigger, Scope: rep.Scope, RequestedByType: rep.RequestedByType, Verdict: verdict, GrayFlag: gray, Reason: reason,
		ListingStatus: newStatus, PrevStatus: status})
}

func noticeFor(event string, seller int64, rep *reportRow, reason, pause string) Notice {
	n := Notice{UserID: seller, Event: event}
	lst := ids.Format(ids.Listing, rep.ListingID)
	switch event {
	case "verification_passed":
		n.Title, n.Body = "验真通过", "挂牌 "+lst+" 验真通过，已进入人工审核。"
	case "verification_gray":
		n.Title, n.Body = "验真发现模型一致性存疑", "挂牌 "+lst+" 已转人工审核，你可以补充说明材料。"
	case "verification_rejected":
		n.Title, n.Body = "验真未通过", "挂牌 "+lst+" 验真未通过："+ReasonText(reason)+"。请修改后重新提交。"
	case "verification_failed":
		n.Title, n.Body = "验真未通过", "挂牌 "+lst+" 本次验真未通过："+ReasonText(reason)+"。"
	case "listing_paused":
		n.Title, n.Body = "挂牌已被系统暂停", "挂牌 "+lst+" 已暂停（"+pauseReasonText(pause)+"）："+ReasonText(reason)+"。"
	case "listing_resumed":
		n.Title, n.Body = "挂牌已恢复", "挂牌 "+lst+" 重新验真通过，已自动恢复。"
	}
	return n
}
