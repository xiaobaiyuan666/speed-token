package verification

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/catalog"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// FamilyVersionPrefix 是「沿用同族基线」的版本名前缀：family-<来源模型>-<日期>。
const FamilyVersionPrefix = "family-"

// familyVersion 生成沿用基线的版本名（最长 64，超长截断来源模型名）。
func familyVersion(from string, now time.Time) string {
	d := now.UTC().Format("20060102")
	max := 64 - len(FamilyVersionPrefix) - 1 - len(d)
	if len(from) > max {
		from = from[:max]
	}
	return FamilyVersionPrefix + from + "-" + d
}

// familyAnswer 去掉答题得分区间（模型大小不同，得分不同；只保留协议形态：对象类型、结束原因、ID 前缀）。
func familyAnswer(ap AnswerProfile) AnswerProfile {
	ap.ScoreMinPPM, ap.ScoreMaxPPM = nil, nil
	return ap
}

// copyBaseline 把来源模型的当前基线复制给一批同族模型（「沿用同族基线」）：
// 复制分词样本与计量系数（计数系数标「等拟合」，probe 约 30 秒内按目标模型重新拟合）、答题协议形态；
// 不复制答题得分区间与速度区间（这两项随模型大小不同，留空 = 不比对）。每个目标设为当前基线。
func (a *API) copyBaseline(w http.ResponseWriter, r *http.Request, b baselineBody) error {
	from := strings.TrimSpace(b.FromModelCode)
	if from == "" || len(b.ModelCodes) == 0 {
		return httpx.BadRequest("baseline_copy 需要 from_model_code 和 model_codes")
	}
	if len(b.ModelCodes) > 200 {
		return httpx.BadRequest("model_codes 一次最多 200 个")
	}
	if b.ModelCode != "" || b.Version != "" || len(b.TokenizerSamples) > 0 || b.MeterCoef != nil || b.AnswerProfile != nil || b.PerfRange != nil ||
		b.SetVersion != "" || len(b.Questions) > 0 || len(b.QuestionIDs) > 0 || b.Status != "" {
		return httpx.BadRequest("type=baseline_copy 只接受 from_model_code、model_codes")
	}
	targets := make([]string, 0, len(b.ModelCodes))
	seen := map[string]bool{}
	for _, c := range b.ModelCodes {
		c = strings.TrimSpace(c)
		if c == "" || seen[c] {
			continue
		}
		if c == from {
			return httpx.BadRequest("目标模型不能是来源模型本身")
		}
		seen[c] = true
		targets = append(targets, c)
	}
	ctx := r.Context()
	sid := staffID(r)
	now := time.Now().UTC()
	version := familyVersion(from, now)
	var out []BaselineView
	err := db.InTx(ctx, a.S.DB, func(tx pgx.Tx) error {
		var src Baseline
		var tk, mc, ap, pr []byte
		err := tx.QueryRow(ctx, `
			SELECT b.id, b.model_code, b.version, b.tokenizer_samples, b.meter_coef, b.answer_profile, b.perf_range, b.collected_at, b.collected_by
			  FROM verification_baselines b JOIN models_catalog m ON m.model_code = b.model_code AND m.baseline_version = b.version
			 WHERE b.model_code = $1`, from).
			Scan(&src.ID, &src.ModelCode, &src.Version, &tk, &mc, &ap, &pr, &src.CollectedAt, &src.CollectedBy)
		if db.IsNoRows(err) {
			return httpx.BadRequest("来源模型 " + from + " 没有当前基线")
		}
		if err != nil {
			return err
		}
		if err := decodeBaseline(&src, tk, mc, ap, pr); err != nil {
			return err
		}
		if len(src.Tokenizer) == 0 {
			return httpx.BadRequest("来源模型 " + from + " 的基线没有分词样本，不能沿用")
		}
		if err := modelsExist(ctx, tx, targets); err != nil {
			return err
		}
		nmc, err := pendingFit(mc)
		if err != nil {
			return err
		}
		apb, _ := json.Marshal(familyAnswer(src.Answer))
		prb, _ := json.Marshal(PerfRange{})
		var by any
		if sid != 0 {
			by = sid
		}
		for _, t := range targets {
			id := ids.New()
			_, err := tx.Exec(ctx, `INSERT INTO verification_baselines (id, model_code, version, tokenizer_samples, meter_coef, answer_profile, perf_range, collected_at, collected_by)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, id, t, version, tk, nmc, apb, prb, now, by)
			if db.IsUniqueViolation(err, "") {
				return httpx.Conflict("模型 " + t + " 今天已经沿用过 " + from + " 的基线")
			}
			if err != nil {
				return err
			}
			if err := catalog.SetBaselineVersion(ctx, tx, t, version); err != nil {
				return err
			}
			if err := audit.Write(ctx, tx, audit.Entry{Action: "verification.baseline_copy", ObjectType: "verification_baseline", ObjectID: ids.Format(ids.Baseline, id),
				After: map[string]any{"model_code": t, "version": version, "from_model_code": from, "from_version": src.Version, "tokenizer_samples": len(src.Tokenizer)}}); err != nil {
				return err
			}
			bl := &Baseline{ID: id, ModelCode: t, Version: version, Tokenizer: src.Tokenizer, Meter: src.Meter, Answer: familyAnswer(src.Answer), CollectedAt: now}
			if sid != 0 {
				bl.CollectedBy = &sid
			}
			if err := decodeBaseline(bl, tk, nmc, apb, prb); err != nil {
				return err
			}
			out = append(out, baselineView(bl, true))
		}
		return nil
	})
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"version": version, "items": out})
	return nil
}
