package asset

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/verification"
)

// 与 verification 的对接（它导出的 Start*/Cancel 函数与挂钩，见 verification/export.go、hooks.go）。集中在这个文件，
// 对方接口变化时只改这里。verification 不 import asset/review，由本组在 Register 里 SetHooks 注册实现。

func startListingVerification(ctx context.Context, q db.Querier, listingID, versionID, applicant int64) error {
	_, err := verification.StartListingVerification(ctx, q, listingID, versionID, applicant)
	return vfyErr(err)
}

// vfyErr 把「已有进行中的验真」转成 409。
func vfyErr(err error) error {
	if errors.Is(err, verification.ErrActive) {
		return httpx.Conflict("该挂牌正在验真或抽检，请稍后再提交")
	}
	return err
}

// changeKindFor 把审核单类型映射到 verification 的变更验真范围。
func changeKindFor(typ int16, full, upstreamChanged bool) verification.ChangeKind {
	switch {
	case typ == enum.ReviewAddressChange && full:
		return verification.ChangeHost
	case typ == enum.ReviewProxyChange:
		return verification.ChangeProxy
	case upstreamChanged:
		return verification.ChangeUpstreamModel
	}
	return verification.ChangeKeyOrLimit
}

func startChangeVerification(ctx context.Context, q db.Querier, listingID, versionID, applicant int64, kind verification.ChangeKind) error {
	_, err := verification.StartChangeVerification(ctx, q, listingID, versionID, applicant, kind)
	return vfyErr(err)
}

// CancelVerification 取消挂牌进行中的验真（撤回、下架、驳回时）。
func CancelVerification(ctx context.Context, q db.Querier, listingID int64, reason string) error {
	_, err := verification.CancelForListing(ctx, q, listingID, reason)
	return err
}

// reusableReport 用 verification 的口径判断报告能否复用（同一资产版本、7 天内、未失败的全量验真）。
func vfyReusable(ctx context.Context, q db.Querier, listingID, versionID int64) (int64, bool, error) {
	return verification.ReusableReport(ctx, q, listingID, versionID)
}

// applyChangeOverhead：版本切换时把该挂牌变更验真实测的附加量写成生效值与最近实测（F5：变更验真本身只写最近实测）；
// 基线为空时初始化，否则不动（附加量明显变大的变更验真已判不通过，到不了这里）。没有实测（该挂牌没跑变更验真、没有样本）时不改。
func applyChangeOverhead(ctx context.Context, tx db.Querier, listingID, versionID int64) error {
	m, ok, err := verification.ChangeOverhead(ctx, tx, listingID, versionID)
	if err != nil || !ok {
		return err
	}
	// 生效分布（max / min / 中位数）与最近实测同进同出，缓存命中验真值随之更新，来源是买家流量时生效值不动
	_, err = tx.Exec(ctx, `UPDATE listings SET overhead_in_tokens = $2, overhead_last_tokens = $2,
		overhead_min_tokens = $4, overhead_last_min_tokens = $4, overhead_median_tokens = $5, overhead_last_median_tokens = $5,
		overhead_cache_verify_ppm = COALESCE($6, overhead_cache_verify_ppm),
		overhead_cache_ppm = CASE WHEN overhead_cache_source IN (2, 3) OR $6::int IS NULL THEN overhead_cache_ppm ELSE $6 END,
		overhead_cache_source = CASE WHEN overhead_cache_source IN (2, 3) THEN overhead_cache_source WHEN $6::int IS NULL THEN overhead_cache_source ELSE 1 END,
		overhead_baseline_tokens = CASE WHEN overhead_baseline_legacy THEN $2 ELSE COALESCE(overhead_baseline_tokens, $2) END,
		overhead_baseline_legacy = false, overhead_measured_at = now(), overhead_report_id = $3
		WHERE id = $1`, listingID, m.Max, m.ReportID, m.Min, m.Median, m.CachePPM)
	return err
}

// registerVerificationHooks 注册 asset 负责的两个挂钩：系统暂停、系统恢复（走本包状态机：网关拦截名单 + 引擎屏蔽 + 审计）。
func registerVerificationHooks() {
	verification.SetHooks(verification.Hooks{
		PauseListing: func(ctx context.Context, tx pgx.Tx, listingID int64, reason string) (bool, error) {
			l, err := GetListing(ctx, tx, listingID, true)
			if err != nil {
				return false, err
			}
			if l.Status != enum.ListingListed {
				return false, nil
			}
			if err := Pause(ctx, tx, listingID, enum.PausedBySystem, reason, "验真或抽检处置"); err != nil {
				return false, err
			}
			return true, nil
		},
		ResumeListing: func(ctx context.Context, tx pgx.Tx, listingID int64) (bool, error) {
			return ResumeAfterVerification(ctx, tx, listingID)
		},
	})
}
