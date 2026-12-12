package upstream

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/pricing/upcost"
)

// 上游倍率降幅异常的自动确认：倍率较上次确认值下降超过 50% 时（upcost.Anomalous）先不跟随改价，等确认。
// 卖家（托管账号是平台管理员）不用逐条点「确认」：同一个新倍率在降价稳定期（upstream_follow_down_stable_sec，与降价跟随同一个滞回）
// 里连续读到 upstream_follow_down_stable_reads 次都没变，系统自动确认（记系统审计），之后照常按稳定期跟随。
// 例外留给卖家确认：降幅超过 80%、新倍率为 0 或不合法、稳定期内读数有变化（读数次数会归零重来，直到稳定）。
var ruleAnomalyAck = automation.Define(automation.Rule{Name: "upstream.anomaly_auto_ack", Version: 1,
	Desc:  "上游倍率降幅超过 50% 时先不跟随改价；同一新倍率在降价稳定期内连续读到且没变、降幅不超过 80% 时，系统自动确认，之后照常跟随。",
	Label: "上游倍率大幅下降稳定后自动确认"})

// anomalyHardStop 报告降幅超过 80%（new × 5 < old）：这类变动一律留给卖家确认。
func anomalyHardStop(oldPPM, newPPM int64) bool { return newPPM*5 < oldPPM }

// autoAckAnomalies 处理还没确认的降幅异常。
func autoAckAnomalies(ctx context.Context, d *app.Deps, p params, now time.Time) error {
	list, err := queryIDs(ctx, d.DB, `SELECT a.id FROM assets a JOIN upstream_cost_changes c ON c.id = a.cost_anomaly_change_id
		WHERE a.deleted_at IS NULL AND c.anomaly AND c.anomaly_ack_at IS NULL AND c.confirmed_at <= $1 ORDER BY a.id LIMIT $2`,
		now.Add(-time.Duration(p.stableSec)*time.Second), evalBatch)
	if err != nil {
		return err
	}
	for _, aid := range list {
		if err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error { return autoAckOne(ctx, tx, aid, p, now) }); err != nil {
			return err
		}
	}
	return nil
}

func autoAckOne(ctx context.Context, tx pgx.Tx, aid int64, p params, now time.Time) error {
	x, err := loadAssetCost(ctx, tx, aid, true)
	if err != nil {
		return err
	}
	var cid int64
	var oldMult, oldPeak *int64
	var newMult, newPeak int64
	var confirmed time.Time
	if err := tx.QueryRow(ctx, `SELECT c.id, c.old_mult_ppm, c.old_peak_ppm, c.new_mult_ppm, c.new_peak_ppm, c.confirmed_at
		FROM assets a JOIN upstream_cost_changes c ON c.id = a.cost_anomaly_change_id WHERE a.id = $1 AND c.anomaly_ack_at IS NULL FOR UPDATE OF c`, aid).
		Scan(&cid, &oldMult, &oldPeak, &newMult, &newPeak, &confirmed); err != nil {
		if db.IsNoRows(err) {
			return nil
		}
		return err
	}
	if oldMult == nil || !upcost.ValidMult(newMult) || newMult <= 0 {
		return nil
	}
	op := int64(upcost.Unit)
	if oldPeak != nil {
		op = *oldPeak
	}
	oldEff, newEff := upcost.EffectiveMultPPM(*oldMult, op), upcost.EffectiveMultPPM(newMult, newPeak)
	if anomalyHardStop(oldEff, newEff) || now.Sub(confirmed) < time.Duration(p.stableSec)*time.Second ||
		x.sameReads < p.stableReads || !x.obsConfirmed() {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE upstream_cost_changes SET anomaly_ack_at = $2, updated_at = $2 WHERE id = $1`, cid, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE assets SET cost_anomaly_change_id = NULL, updated_at = $3 WHERE id = $1 AND cost_anomaly_change_id = $2`, aid, cid, now); err != nil {
		return err
	}
	_, err = automation.Done(ctx, tx, automation.Action{Rule: ruleAnomalyAck, ObjectType: "asset", ObjectID: ids.Format(ids.Asset, aid), UserID: x.sellerID,
		AuditAction: "upstream_cost.anomaly_ack", Before: map[string]any{"anomaly_ack_at": nil},
		After: map[string]any{"change_id": ids.Format(ids.UpstreamCostChange, cid), "mult": upcost.FormatDecimal(newMult, upcost.Unit),
			"peak": upcost.FormatDecimal(newPeak, upcost.Unit)},
		Basis: map[string]any{"old_effective_ppm": oldEff, "new_effective_ppm": newEff, "same_reads": x.sameReads, "stable_reads": p.stableReads,
			"stable_sec": p.stableSec, "confirmed_at": confirmed}}, now)
	return err
}
