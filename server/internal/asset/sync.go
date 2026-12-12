package asset

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/pricing"
)

// 引擎同步（worker）。
//
// 四个 kind（deployment.upsert / block / unblock / delete）用同一个对齐函数：按 listing 的当前状态把引擎调整到目标形态，
// 幂等、写绝对值，所以旧版本任务直接返回 outbox.ErrSuperseded（同一对象串行，较新的任务会做全量对齐）。
//
//	正式 deployment（model_info.id = lst_…，model_name = 统一模型名，价格写 litellm_params，带 weight 与 order）：
//	  LISTED                        存在、参数为当前值、未屏蔽
//	  PAUSED                        存在、已屏蔽（/model/block；网关拦截名单先于它生效）
//	  PENDING_REVIEW 且已审核通过    注册 → 屏蔽 → 回读校验 id、model_name、四项单价、weight、order、rpm、tpm → 解除屏蔽 → 置 LISTED
//	  DELISTED                      等一个配置轮询周期（PollInterval）后删除；进行中的请求不打断
//	  其他                          不存在
//	验真 deployment（model_name = __verify__/lst_…，model_info.id = v_lst_…）：由 verification 管理生命周期，
//	  它用对象 ID v_lst_…、版本号 = 验真报告 ID 入队 deployment.upsert / delete；这里按挂牌当前配置组装，
//	  有待验真的变更（换 Key、换地址、改配置）时用新配置。正式 deployment 的对齐不碰验真 deployment。
//
// 回读不一致返回 outbox.Permanent，listing 的 engine_state 记「同步失败」、不放行（留在 PENDING_REVIEW），由运营在同步任务页重试。

// PollInterval 是引擎多实例同步配置的轮询周期（PROXY_CONFIG_RELOAD_INTERVAL_SECONDS，默认 30 秒）；下架后等它一个周期再删除。
var PollInterval = 30 * time.Second

// SyncHandlers 返回本模块负责的引擎同步任务处理函数。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler {
	h := func(kind string) outbox.Handler {
		return func(ctx context.Context, t outbox.Task) error { return reconcile(ctx, d, kind, t) }
	}
	return map[string]outbox.Handler{
		outbox.KindDeploymentUpsert:  h(outbox.KindDeploymentUpsert),
		outbox.KindDeploymentBlock:   h(outbox.KindDeploymentBlock),
		outbox.KindDeploymentUnblock: h(outbox.KindDeploymentUnblock),
		outbox.KindDeploymentDelete:  h(outbox.KindDeploymentDelete),
	}
}

// Reconcile 立即按 listing 当前状态对齐引擎（worker、集成测试用；正常路径经 outbox）。
func Reconcile(ctx context.Context, d *app.Deps, listingID int64) error {
	l, err := GetListing(ctx, d.DB, listingID, false)
	if err != nil {
		return err
	}
	return reconcile(ctx, d, outbox.KindDeploymentUpsert, outbox.Task{ObjectID: ids.Format(ids.Listing, listingID), ObjectVersion: l.Version})
}

// ExpectedDeployment 组装挂牌当前应在引擎里的正式 deployment，给每小时的引擎核对比对用。
// 与同步任务用同一个 buildSpec，只是不解密上游 Key（APIKey 留空、不写 kms.decrypt 审计）：engine.VerifyDeployment 不比 api_key。
func ExpectedDeployment(ctx context.Context, d *app.Deps, l *Listing) (engine.Deployment, error) {
	a, err := GetAsset(ctx, d.DB, l.AssetID, false)
	if err != nil {
		return engine.Deployment{}, err
	}
	return buildSpec(ctx, d, l, a, false, nil)
}

func reconcile(ctx context.Context, d *app.Deps, kind string, t outbox.Task) error {
	if d.Engine == nil || !d.Engine.HasMasterKey() {
		return errors.New("asset: 当前进程没有 LiteLLM master key（引擎同步只在 worker 执行）")
	}
	if strings.HasPrefix(t.ObjectID, "v_") {
		return reconcileVerify(ctx, d, kind, t)
	}
	lid, err := ids.Parse(ids.Listing, t.ObjectID)
	if err != nil {
		return outbox.Permanent(fmt.Errorf("asset: object_id %q 不是挂牌 ID", t.ObjectID))
	}
	l, err := GetListing(ctx, d.DB, lid, false)
	if errors.Is(err, ErrNotFound) {
		// 从未提交就被删除的草稿：引擎里不可能有它；保险起见删一次
		return d.Engine.ModelDelete(ctx, t.ObjectID)
	}
	if err != nil {
		return err
	}
	if t.ObjectVersion < l.Version {
		return outbox.ErrSuperseded
	}
	a, err := GetAsset(ctx, d.DB, l.AssetID, false)
	if err != nil {
		return err
	}
	ext := ids.Format(ids.Listing, l.ID)
	var state int16
	activated := false

	switch {
	case l.Status == enum.ListingListed:
		if err := ensureFormal(ctx, d, l, a, true); err != nil {
			return markFailed(ctx, d, l, t.ObjectVersion, err)
		}
		state = enum.EngineActive
	case l.Status == enum.ListingPaused:
		if err := ensureFormal(ctx, d, l, a, false); err != nil {
			return markFailed(ctx, d, l, t.ObjectVersion, err)
		}
		state = enum.EngineBlocked
	case l.Status == enum.ListingPendingReview && l.ActivationRequestedAt != nil:
		if err := activate(ctx, d, l, a); err != nil {
			return markFailed(ctx, d, l, t.ObjectVersion, err)
		}
		state, activated = enum.EngineActive, true
	case l.Status == enum.ListingDelisted:
		if l.DelistedAt != nil {
			// 下架：在暂停（网关拦截 + 引擎屏蔽）基础上等一个轮询周期再删除，进行中的请求不打断
			if wait := l.DelistedAt.Add(PollInterval).Sub(nowOf(d)); wait > 0 && wait <= PollInterval {
				_ = d.Engine.ModelBlock(ctx, ext)
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(wait):
				}
			}
		}
		if err := d.Engine.ModelDelete(ctx, ext); err != nil {
			return err
		}
		state = enum.EngineNotSynced
	default:
		if err := d.Engine.ModelDelete(ctx, ext); err != nil {
			return err
		}
		state = enum.EngineNotSynced
	}

	err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
		cur, err := GetListing(ctx, tx, l.ID, true)
		if err != nil {
			return err
		}
		if cur.Version != t.ObjectVersion {
			return nil // 期间又有变化，交给新任务
		}
		if activated && cur.Status == enum.ListingPendingReview && cur.ActivationRequestedAt != nil {
			if err := Transition(ctx, tx, cur, Move{To: enum.ListingListed, ActorType: enum.ActorSystem, NoSync: true, Now: nowOf(d), Action: "listing.listed"}); err != nil {
				return err
			}
			if err := pricing.RecomputeLowBalance(ctx, tx, cur.ModelCode, nowOf(d)); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `UPDATE listings SET engine_state = $2, engine_synced_version = $3 WHERE id = $1`, l.ID, state, t.ObjectVersion)
		return err
	})
	if err == nil && activated {
		listingsync.RefreshMarket(ctx, d, l.ModelCode)
	}
	return err
}

// reconcileVerify 处理验真 deployment（对象 ID v_lst_…）：upsert 注册或更新，delete 删除。
func reconcileVerify(ctx context.Context, d *app.Deps, kind string, t outbox.Task) error {
	lext := strings.TrimPrefix(t.ObjectID, "v_")
	lid, err := ids.Parse(ids.Listing, lext)
	if err != nil {
		return outbox.Permanent(fmt.Errorf("asset: object_id %q 不是验真 deployment ID", t.ObjectID))
	}
	if kind == outbox.KindDeploymentDelete {
		return d.Engine.ModelDelete(ctx, t.ObjectID)
	}
	l, err := GetListing(ctx, d.DB, lid, false)
	if errors.Is(err, ErrNotFound) {
		return outbox.Permanent(fmt.Errorf("asset: 挂牌 %s 不存在", lext))
	}
	if err != nil {
		return err
	}
	switch kind {
	case outbox.KindDeploymentBlock:
		return d.Engine.ModelBlock(ctx, t.ObjectID)
	case outbox.KindDeploymentUnblock:
		return d.Engine.ModelUnblock(ctx, t.ObjectID)
	}
	if l.Status == enum.ListingDelisted || l.Status == enum.ListingDraft || l.Status == enum.ListingRejected {
		// 已撤回、驳回、下架：不再需要验真通道
		return outbox.Permanent(fmt.Errorf("asset: 挂牌 %s 当前状态 %s 不注册验真 deployment", lext, enum.ListingStatus(l.Status).Code()))
	}
	a, err := GetAsset(ctx, d.DB, l.AssetID, false)
	if err != nil {
		return err
	}
	return ensureVerify(ctx, d, l, a)
}

func markFailed(ctx context.Context, d *app.Deps, l *Listing, version int64, cause error) error {
	var mm *engine.MismatchError
	if !errors.As(cause, &mm) {
		return cause // 网络、引擎暂时不可用：按退避重试
	}
	_, _ = d.DB.Exec(ctx, `UPDATE listings SET engine_state = $2 WHERE id = $1 AND version = $3`, l.ID, enum.EngineSyncFailed, version)
	d.Log.Error("asset: deployment 回读不一致，不放行", "listing", ids.Format(ids.Listing, l.ID), "err", cause)
	return outbox.Permanent(cause)
}

// openKey 解密上游 Key 并写 kms.decrypt 审计。
func openKey(ctx context.Context, d *app.Deps, a *Asset, pending bool, use string) ([]byte, error) {
	key, err := OpenUpstreamKey(ctx, d.DB, d.Opener, a.ID, pending)
	if err != nil {
		return nil, err
	}
	if err := audit.Write(ctx, d.DB, audit.Entry{ActorType: enum.ActorSystem, Action: "kms.decrypt", ObjectType: "asset",
		ObjectID: ids.Format(ids.Asset, a.ID), After: map[string]any{"purpose": string(crypto.PurposeUpstreamKey), "use": use}}); err != nil {
		crypto.Zero(key)
		return nil, err
	}
	return key, nil
}

// buildSpec 组装 listing 的 deployment（verify 为真时用待生效配置组装验真 deployment）。
func buildSpec(ctx context.Context, d *app.Deps, l *Listing, a *Asset, verify bool, key []byte) (engine.Deployment, error) {
	if l.CurrentPriceID == nil {
		return engine.Deployment{}, outbox.Permanent(errors.New("asset: 挂牌没有价格版本"))
	}
	v, err := pricing.GetVersion(ctx, d.DB, *l.CurrentPriceID)
	if err != nil {
		return engine.Deployment{}, err
	}
	spec := engine.DeploymentSpec{
		ListingID: ids.Format(ids.Listing, l.ID), ModelCode: l.ModelCode, Protocol: a.Protocol, UpstreamModel: l.UpstreamModel,
		BaseURL: a.BaseURL, APIKey: string(key), Prices: v.Prices, Weight: max(l.Weight, 1), RouteTier: l.RouteTier,
		RPM: l.RPM, TPM: l.TPM, TimeoutSec: a.TimeoutSec, StreamTimeout: a.StreamTimeoutSec,
	}
	if spec.RouteTier == 0 {
		spec.RouteTier = enum.TierNormal
	}
	// 目录模型类型决定 provider 前缀（重排用 hosted_vllm/）；查不到按对话模型
	_ = d.DB.QueryRow(ctx, `SELECT kind FROM models_catalog WHERE model_code = $1`, l.ModelCode).Scan(&spec.Kind)
	if !verify {
		// 平台采购预留：供应商开放挂牌的引擎限速扣掉生效中的预留量；没有预留时原样
		if spec.RPM, spec.TPM, err = EffectiveLimits(ctx, d.DB, l, spec.RPM, spec.TPM); err != nil {
			return engine.Deployment{}, err
		}
	}
	if verify {
		spec.Verify, spec.Weight, spec.RouteTier = true, 1, enum.TierNormal
		if l.PendingUpstreamModel != nil {
			spec.UpstreamModel = *l.PendingUpstreamModel
		}
		if l.PendingRPM != nil {
			spec.RPM = *l.PendingRPM
		}
		if l.PendingTPM != nil {
			spec.TPM = *l.PendingTPM
		}
		if a.PendingBaseURL != nil {
			spec.BaseURL = *a.PendingBaseURL
		}
	}
	// 配了卖家出站代理：api_base 改走 egress 反代（正式 deployment 走 f 槽位；验真 deployment 在有待生效变更时按
	// 待生效配置走 p 槽位或直连）。去掉代理、换代理生效后重新 upsert，api_base 随之切换并回读校验。
	eb, err := engineEgressBase(d, a, verify)
	if err != nil {
		return engine.Deployment{}, err
	}
	spec.EgressBase = eb
	return engine.Build(spec)
}

func ensureFormal(ctx context.Context, d *app.Deps, l *Listing, a *Asset, active bool) error {
	key, err := openKey(ctx, d, a, false, "deployment")
	if err != nil {
		return err
	}
	defer crypto.Zero(key)
	dep, err := buildSpec(ctx, d, l, a, false, key)
	if err != nil {
		return err
	}
	if err := d.Engine.UpsertDeployment(ctx, dep); err != nil {
		return err
	}
	if active {
		return d.Engine.ModelUnblock(ctx, dep.ModelInfo.ID)
	}
	return d.Engine.ModelBlock(ctx, dep.ModelInfo.ID)
}

// activate 上架挂牌，注册正式 deployment 后先屏蔽，回读校验通过后再解除屏蔽。
// 此处不按 deployment ID 实际调用上游，内部验真 Key 仅由 probe 持有。
func activate(ctx context.Context, d *app.Deps, l *Listing, a *Asset) error {
	key, err := openKey(ctx, d, a, false, "deployment")
	if err != nil {
		return err
	}
	defer crypto.Zero(key)
	dep, err := buildSpec(ctx, d, l, a, false, key)
	if err != nil {
		return err
	}
	id := dep.ModelInfo.ID
	_, err = d.Engine.ModelInfo(ctx, id)
	switch {
	case errors.Is(err, engine.ErrNotFound):
		if err := d.Engine.ModelNew(ctx, dep); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		if err := d.Engine.ModelUpdate(ctx, id, dep); err != nil {
			return err
		}
	}
	if err := d.Engine.ModelBlock(ctx, id); err != nil {
		return err
	}
	got, err := d.Engine.ModelInfo(ctx, id)
	if err != nil {
		return fmt.Errorf("asset: 回读 %s: %w", id, err)
	}
	if err := engine.VerifyDeployment(dep, got); err != nil {
		return err
	}
	return d.Engine.ModelUnblock(ctx, id)
}

func ensureVerify(ctx context.Context, d *app.Deps, l *Listing, a *Asset) error {
	pending := a.PendingVersionID != nil
	key, err := openKey(ctx, d, a, pending, "verify_deployment")
	if err != nil {
		return err
	}
	defer crypto.Zero(key)
	dep, err := buildSpec(ctx, d, l, a, true, key)
	if err != nil {
		return err
	}
	if err := d.Engine.UpsertDeployment(ctx, dep); err != nil {
		var mm *engine.MismatchError
		if errors.As(err, &mm) {
			return outbox.Permanent(err)
		}
		return err
	}
	return nil
}
