package verification

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/catalog"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/tokencount"
	"speedtoken/server/internal/platform/tokenizer"
)

// 管理端「模型目录 → 验真基线与题集版本」（/api/admin/baselines「每个模型上目录前必须先采集完验真基线」）。
// GET ?type=baseline（默认）| question_set；POST body.type = baseline | question_set | question_status | baseline_refit（重新拟合计数系数）。

// BaselineView 是基线的展示数据（只有数字，不含题目）。
type BaselineView struct {
	ID                  string                 `json:"id"`
	ModelCode           string                 `json:"model_code"`
	Version             string                 `json:"version"`
	Active              bool                   `json:"active"` // 等于 models_catalog.baseline_version
	TokenizerSampleRefs int                    `json:"tokenizer_sample_count"`
	TokenizerSamples    map[string]SampleCount `json:"tokenizer_samples"`
	MeterCoef           MeterCoef              `json:"meter_coef"`
	Counter             CounterView            `json:"counter"` // 平台计数系数与拟合结果
	AnswerProfile       AnswerProfile          `json:"answer_profile"`
	PerfRange           PerfRange              `json:"perf_range"`
	CollectedAt         time.Time              `json:"collected_at"`
	CollectedBy         *string                `json:"collected_by"`
}

// CounterView 是基线里的平台计数系数（拟合产出；没拟合的分量为 null，按默认值或旧口径计）与拟合结果。
type CounterView struct {
	CJK        *float64        `json:"cjk"`
	Word       *float64        `json:"word"`
	Other      *float64        `json:"other"`
	Digit      *float64        `json:"digit"`
	Symbol     *float64        `json:"symbol"`
	USymbol    *float64        `json:"usymbol"`
	Base       *float64        `json:"base"`
	PerMessage *float64        `json:"per_message"`
	ToolBase   *float64        `json:"tool_base"`
	PerTool    *float64        `json:"per_tool"`
	Fit        *tokencount.Fit `json:"fit"` // nil = 旧基线、没有拟合信息（照旧口径计数，只记录不判罚）
	// Tokenizer 是真实分词器的选择结果；nil = 升级前拟合的基线（重新拟合后才有）
	Tokenizer *tokencount.TokenizerFit `json:"tokenizer"`
	// TokenizerSource 是选中分词器的来源（官方下载地址、许可、SHA256）；没选中为 nil
	TokenizerSource *tokenizer.Info `json:"tokenizer_source"`
}

func counterView(c tokencount.Coef) CounterView {
	f := func(v float64, comp string) *float64 {
		if c.Fit.Has(comp) {
			x := v
			return &x
		}
		return nil
	}
	nz := func(v float64) *float64 {
		if v == 0 {
			return nil
		}
		x := v
		return &x
	}
	return CounterView{CJK: f(c.CJK, tokencount.CompCJK), Word: f(c.Word, tokencount.CompWord), Other: f(c.Other, tokencount.CompOther),
		Digit: f(c.Digit, tokencount.CompDigit), Symbol: f(c.Symbol, tokencount.CompSymbol), USymbol: f(c.USymbol, tokencount.CompUSymbol),
		Base: f(c.Base, tokencount.CompBase), PerMessage: nz(c.PerMessage), ToolBase: nz(c.ToolBase), PerTool: nz(c.PerTool), Fit: c.Fit,
		Tokenizer: c.Tokenizer, TokenizerSource: tokenizerSource(c.Tokenizer)}
}

func tokenizerSource(tf *tokencount.TokenizerFit) *tokenizer.Info {
	if !tf.Active() {
		return nil
	}
	if info, ok := tokenizer.Lookup(tf.Name); ok {
		return &info
	}
	return nil
}

// QuestionSetView 是题集版本的汇总（api 进程解不开题目，只给数量与范围）。
type QuestionSetView struct {
	SetVersion string           `json:"set_version"`
	Counts     map[string]int64 `json:"counts"` // 按题型的启用题数
	Enabled    int64            `json:"enabled"`
	Disabled   int64            `json:"disabled"`
	ModelScope []string         `json:"model_scope"` // 题目适用的模型并集；空表示通用
	CreatedAt  time.Time        `json:"created_at"`
	Questions  []QuestionMeta   `json:"questions"`
}

// QuestionMeta 是一道题的元数据。
type QuestionMeta struct {
	ID         string            `json:"id"`
	Kind       enum.QuestionKind `json:"kind"`
	ModelScope []string          `json:"model_scope"`
	Status     string            `json:"status"` // enabled / disabled
	CreatedAt  time.Time         `json:"created_at"`
}

func (a *API) baselinesGet(w http.ResponseWriter, r *http.Request) error {
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	ctx := r.Context()
	switch q.Get("type") {
	case "", "baseline":
		return a.listBaselines(ctx, w, pg, q.Get("model_code"))
	case "question_set":
		return a.listQuestionSets(ctx, w, pg, q.Get("model_code"))
	}
	return httpx.BadRequest("type 只能是 baseline 或 question_set")
}

func (a *API) listBaselines(ctx context.Context, w http.ResponseWriter, pg httpx.Page, model string) error {
	var total int64
	if err := a.S.DB.QueryRow(ctx, `SELECT count(*) FROM verification_baselines WHERE ($1 = '' OR model_code = $1)`, model).Scan(&total); err != nil {
		return err
	}
	rows, err := a.S.DB.Query(ctx, `
		SELECT b.id, b.model_code, b.version, b.tokenizer_samples, b.meter_coef, b.answer_profile, b.perf_range, b.collected_at, b.collected_by,
		       COALESCE(b.version = m.baseline_version, false)
		  FROM verification_baselines b LEFT JOIN models_catalog m ON m.model_code = b.model_code
		 WHERE ($1 = '' OR b.model_code = $1)
		 ORDER BY b.model_code, b.collected_at DESC, b.id DESC LIMIT $2 OFFSET $3`, model, pg.PageSize, pg.Offset())
	if err != nil {
		return err
	}
	defer rows.Close()
	var items []BaselineView
	for rows.Next() {
		var b Baseline
		var tk, mc, ap, pr []byte
		var active bool
		if err := rows.Scan(&b.ID, &b.ModelCode, &b.Version, &tk, &mc, &ap, &pr, &b.CollectedAt, &b.CollectedBy, &active); err != nil {
			return err
		}
		if err := decodeBaseline(&b, tk, mc, ap, pr); err != nil {
			return err
		}
		items = append(items, baselineView(&b, active))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, pg))
	return nil
}

func baselineView(b *Baseline, active bool) BaselineView {
	v := BaselineView{ID: ids.Format(ids.Baseline, b.ID), ModelCode: b.ModelCode, Version: b.Version, Active: active,
		TokenizerSampleRefs: len(b.Tokenizer), TokenizerSamples: b.Tokenizer, MeterCoef: b.Meter, Counter: counterView(b.Count), AnswerProfile: b.Answer, PerfRange: b.Perf,
		CollectedAt: b.CollectedAt.UTC()}
	if v.TokenizerSamples == nil {
		v.TokenizerSamples = map[string]SampleCount{}
	}
	if b.CollectedBy != nil {
		v.CollectedBy = strp(ids.Format(ids.Staff, *b.CollectedBy))
	}
	return v
}

func (a *API) listQuestionSets(ctx context.Context, w http.ResponseWriter, pg httpx.Page, model string) error {
	var total int64
	if err := a.S.DB.QueryRow(ctx, `SELECT count(DISTINCT set_version) FROM verification_questions
		WHERE ($1 = '' OR cardinality(model_scope) = 0 OR $1 = ANY (model_scope))`, model).Scan(&total); err != nil {
		return err
	}
	rows, err := a.S.DB.Query(ctx, `
		WITH sets AS (
			SELECT set_version, min(created_at) AS created_at FROM verification_questions
			 WHERE ($1 = '' OR cardinality(model_scope) = 0 OR $1 = ANY (model_scope))
			 GROUP BY set_version ORDER BY min(created_at) DESC LIMIT $2 OFFSET $3)
		SELECT q.id, q.set_version, q.kind, q.model_scope, q.status, q.created_at, s.created_at
		  FROM verification_questions q JOIN sets s ON s.set_version = q.set_version
		 ORDER BY s.created_at DESC, q.set_version, q.id`, model, pg.PageSize, pg.Offset())
	if err != nil {
		return err
	}
	defer rows.Close()
	var items []QuestionSetView
	idx := map[string]int{}
	for rows.Next() {
		var id int64
		var set string
		var kind, status int16
		var scope []string
		var created, setCreated time.Time
		if err := rows.Scan(&id, &set, &kind, &scope, &status, &created, &setCreated); err != nil {
			return err
		}
		i, ok := idx[set]
		if !ok {
			items = append(items, QuestionSetView{SetVersion: set, Counts: map[string]int64{}, ModelScope: []string{}, CreatedAt: setCreated.UTC(), Questions: []QuestionMeta{}})
			i = len(items) - 1
			idx[set] = i
		}
		v := &items[i]
		st := "enabled"
		if status == 1 {
			v.Enabled++
			v.Counts[enum.QuestionKind(kind).Code()]++
		} else {
			st = "disabled"
			v.Disabled++
		}
		if scope == nil {
			scope = []string{}
		}
		for _, m := range scope {
			if !contains(v.ModelScope, m) {
				v.ModelScope = append(v.ModelScope, m)
			}
		}
		v.Questions = append(v.Questions, QuestionMeta{ID: ids.Format(ids.Question, id), Kind: enum.QuestionKind(kind), ModelScope: scope, Status: st, CreatedAt: created.UTC()})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, pg))
	return nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// baselineBody 是 POST /api/admin/baselines 的请求体（三种 type 共用，未用到的字段留空）。
type baselineBody struct {
	Type string `json:"type"`
	// type = baseline
	ModelCode        string                 `json:"model_code"`
	Version          string                 `json:"version"`
	TokenizerSamples map[string]SampleCount `json:"tokenizer_samples"`
	MeterCoef        *MeterCoef             `json:"meter_coef"`
	AnswerProfile    *AnswerProfile         `json:"answer_profile"`
	PerfRange        *PerfRange             `json:"perf_range"`
	CollectedAt      *time.Time             `json:"collected_at"`
	// Activate 为 true（默认）时同一事务里把它设为模型当前基线（catalog.SetBaselineVersion，models_catalog.baseline_version）
	Activate *bool `json:"activate"`
	// type = question_set
	SetVersion string          `json:"set_version"`
	Questions  []questionInput `json:"questions"`
	// type = baseline_copy（「沿用同族基线」）：把 from_model_code 的当前基线复制给 model_codes
	FromModelCode string   `json:"from_model_code"`
	ModelCodes    []string `json:"model_codes"`
	// type = question_status
	QuestionIDs []string `json:"question_ids"`
	Status      string   `json:"status"`
}

type questionInput struct {
	Kind       string          `json:"kind"`
	ModelScope []string        `json:"model_scope"`
	Payload    QuestionPayload `json:"payload"`
}

func (a *API) baselinesPost(w http.ResponseWriter, r *http.Request) error {
	var body baselineBody
	if err := httpx.ReadJSON(w, r, &body, 8<<20); err != nil {
		return err
	}
	switch body.Type {
	case "baseline":
		return a.createBaseline(w, r, body)
	case "question_set":
		return a.createQuestionSet(w, r, body)
	case "question_status":
		return a.setQuestionStatus(w, r, body)
	case "baseline_refit":
		return a.refitBaseline(w, r, body)
	case "baseline_copy":
		return a.copyBaseline(w, r, body)
	}
	return httpx.BadRequest("type 只能是 baseline、question_set、question_status、baseline_refit、baseline_copy")
}

func modelsExist(ctx context.Context, q db.Querier, codes []string) error {
	for _, c := range codes {
		var ok bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM models_catalog WHERE model_code = $1)`, c).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return httpx.BadRequest("模型 " + c + " 不在目录里")
		}
	}
	return nil
}

func (a *API) createBaseline(w http.ResponseWriter, r *http.Request, b baselineBody) error {
	if !reVersion.MatchString(b.Version) {
		return httpx.BadRequest("version 只能是字母、数字、点、下划线、连字符，最长 64")
	}
	if b.SetVersion != "" || len(b.Questions) > 0 || len(b.QuestionIDs) > 0 || b.Status != "" {
		return httpx.BadRequest("type=baseline 不接受题集字段")
	}
	if len(b.TokenizerSamples) > 1000 {
		return httpx.BadRequest("tokenizer_samples 最多 1000 条")
	}
	for ref, sc := range b.TokenizerSamples {
		if ref == "" || len(ref) > 64 || sc.In <= 0 || (sc.Out != nil && *sc.Out < 0) {
			return httpx.BadRequest("tokenizer_samples 的键必须是题目 ref，in 为正整数")
		}
	}
	mc, ap, pr := MeterCoef{}, AnswerProfile{}, PerfRange{}
	if b.MeterCoef != nil {
		mc = *b.MeterCoef
	}
	if b.AnswerProfile != nil {
		ap = *b.AnswerProfile
	}
	if b.PerfRange != nil {
		pr = *b.PerfRange
	}
	for _, v := range []*int64{mc.InCoefPPM, mc.OutCoefPPM, mc.TolInPPM, mc.TolOutPPM, mc.TokenizerTolPPM} {
		if v != nil && (*v < 0 || *v > 10_000_000) {
			return httpx.BadRequest("meter_coef 的取值为 0–10,000,000 ppm")
		}
	}
	for _, v := range []*int64{ap.ScoreMinPPM, ap.ScoreMaxPPM} {
		if v != nil && (*v < 0 || *v > 1_000_000) {
			return httpx.BadRequest("answer_profile 的得分为 0–1,000,000 ppm")
		}
	}
	if ap.ScoreMinPPM != nil && ap.ScoreMaxPPM != nil && *ap.ScoreMinPPM > *ap.ScoreMaxPPM {
		return httpx.BadRequest("score_min_ppm 不能大于 score_max_ppm")
	}
	for _, pair := range [][2]*float64{{pr.TTFTMsMin, pr.TTFTMsMax}, {pr.TPSMin, pr.TPSMax}} {
		for _, v := range pair {
			if v != nil && *v < 0 {
				return httpx.BadRequest("perf_range 不能为负")
			}
		}
		if pair[0] != nil && pair[1] != nil && *pair[0] > *pair[1] {
			return httpx.BadRequest("perf_range 的下界不能大于上界")
		}
	}
	ctx := r.Context()
	sid := staffID(r)
	collected := time.Now().UTC()
	if b.CollectedAt != nil {
		collected = b.CollectedAt.UTC()
	}
	activate := b.Activate == nil || *b.Activate
	tk, _ := json.Marshal(nonNilMap(b.TokenizerSamples))
	mcb, _ := json.Marshal(mc)
	mcb, _ = pendingFit(mcb) // 计数系数由 probe 的 verification.baseline_fit 任务拟合
	apb, _ := json.Marshal(ap)
	prb, _ := json.Marshal(pr)
	id := ids.New()
	err := db.InTx(ctx, a.S.DB, func(tx pgx.Tx) error {
		if err := modelsExist(ctx, tx, []string{b.ModelCode}); err != nil {
			return err
		}
		var by any
		if sid != 0 {
			by = sid
		}
		_, err := tx.Exec(ctx, `INSERT INTO verification_baselines (id, model_code, version, tokenizer_samples, meter_coef, answer_profile, perf_range, collected_at, collected_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, id, b.ModelCode, b.Version, tk, mcb, apb, prb, collected, by)
		if db.IsUniqueViolation(err, "") {
			return httpx.Conflict("该模型已有同名基线版本")
		}
		if err != nil {
			return err
		}
		if activate {
			if err := catalog.SetBaselineVersion(ctx, tx, b.ModelCode, b.Version); err != nil {
				return err
			}
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "verification.baseline_create", ObjectType: "verification_baseline", ObjectID: ids.Format(ids.Baseline, id),
			After: map[string]any{"model_code": b.ModelCode, "version": b.Version, "tokenizer_samples": len(b.TokenizerSamples), "activate": activate}})
	})
	if err != nil {
		return err
	}
	bl := &Baseline{ID: id, ModelCode: b.ModelCode, Version: b.Version, Tokenizer: nonNilMap(b.TokenizerSamples), Meter: mc, Answer: ap, Perf: pr, CollectedAt: collected,
		Count: tokencount.Coef{Fit: &tokencount.Fit{Status: tokencount.FitPending}}}
	if sid != 0 {
		bl.CollectedBy = &sid
	}
	httpx.WriteJSON(w, http.StatusCreated, baselineView(bl, activate))
	return nil
}

// refitBaseline 把一份基线标为「等拟合」：改了容差、没拟合内容占比上限，或补登了题目之后用；
// probe 的 verification.baseline_fit 任务约 30 秒内重新拟合，网关的模型快照随后刷新。
func (a *API) refitBaseline(w http.ResponseWriter, r *http.Request, b baselineBody) error {
	if b.ModelCode == "" || b.Version == "" {
		return httpx.BadRequest("baseline_refit 需要 model_code 和 version")
	}
	if len(b.TokenizerSamples) > 0 || b.MeterCoef != nil || b.AnswerProfile != nil || b.PerfRange != nil || b.SetVersion != "" || len(b.Questions) > 0 ||
		len(b.QuestionIDs) > 0 || b.Status != "" {
		return httpx.BadRequest("type=baseline_refit 只接受 model_code、version")
	}
	ctx := r.Context()
	var out *Baseline
	var active bool
	err := db.InTx(ctx, a.S.DB, func(tx pgx.Tx) error {
		var bl Baseline
		var tk, mc, ap, pr []byte
		err := tx.QueryRow(ctx, `
			SELECT b.id, b.model_code, b.version, b.tokenizer_samples, b.meter_coef, b.answer_profile, b.perf_range, b.collected_at, b.collected_by,
			       COALESCE(b.version = m.baseline_version, false)
			  FROM verification_baselines b LEFT JOIN models_catalog m ON m.model_code = b.model_code
			 WHERE b.model_code = $1 AND b.version = $2 FOR UPDATE OF b`, b.ModelCode, b.Version).
			Scan(&bl.ID, &bl.ModelCode, &bl.Version, &tk, &mc, &ap, &pr, &bl.CollectedAt, &bl.CollectedBy, &active)
		if db.IsNoRows(err) {
			return httpx.NotFound("基线不存在")
		}
		if err != nil {
			return err
		}
		var before any
		var old tokencount.Coef
		if json.Unmarshal(mc, &old) == nil && old.Fit != nil {
			before = map[string]any{"status": old.Fit.Status, "err_ppm": old.Fit.ErrPPM}
		}
		nmc, err := pendingFit(mc)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE verification_baselines SET meter_coef = $2 WHERE id = $1`, bl.ID, nmc); err != nil {
			return err
		}
		if err := decodeBaseline(&bl, tk, nmc, ap, pr); err != nil {
			return err
		}
		out = &bl
		return audit.Write(ctx, tx, audit.Entry{Action: "verification.baseline_refit", ObjectType: "verification_baseline", ObjectID: ids.Format(ids.Baseline, bl.ID),
			Before: before, After: map[string]any{"model_code": bl.ModelCode, "version": bl.Version, "fit": "pending"}})
	})
	if err != nil {
		return err
	}
	httpx.OK(w, baselineView(out, active))
	return nil
}

func nonNilMap(m map[string]SampleCount) map[string]SampleCount {
	if m == nil {
		return map[string]SampleCount{}
	}
	return m
}

func (a *API) createQuestionSet(w http.ResponseWriter, r *http.Request, b baselineBody) error {
	if !reVersion.MatchString(b.SetVersion) || b.SetVersion == builtinSetVersion {
		return httpx.BadRequest("set_version 只能是字母、数字、点、下划线、连字符，最长 64，且不能用保留名")
	}
	if b.ModelCode != "" || b.Version != "" || len(b.TokenizerSamples) > 0 || len(b.QuestionIDs) > 0 || b.Status != "" {
		return httpx.BadRequest("type=question_set 不接受基线字段")
	}
	if len(b.Questions) == 0 || len(b.Questions) > 500 {
		return httpx.BadRequest("questions 为 1–500 道")
	}
	if a.S.Sealer == nil {
		return errors.New("verification: 当前进程不能加密题目")
	}
	type prepared struct {
		id    int64
		kind  int16
		scope []string
		enc   []byte
	}
	refs := map[string]bool{}
	var scopes []string
	var list []prepared
	ctx := r.Context()
	for i, q := range b.Questions {
		kind, err := enum.ParseQuestionKind(q.Kind)
		if err != nil {
			return httpx.BadRequest("第 " + itoa(i+1) + " 题：kind 取 tokenizer、capability、question_set、meter")
		}
		if err := q.Payload.validate(kind); err != nil {
			return httpx.BadRequest("第 " + itoa(i+1) + " 题：" + err.Error())
		}
		key := q.Kind + "/" + q.Payload.Ref
		if refs[key] {
			return httpx.BadRequest("第 " + itoa(i+1) + " 题：同一题型下 ref 重复")
		}
		refs[key] = true
		scope := q.ModelScope
		if scope == nil {
			scope = []string{}
		}
		for _, m := range scope {
			if !contains(scopes, m) {
				scopes = append(scopes, m)
			}
		}
		id := ids.New()
		plain, _ := json.Marshal(q.Payload)
		sealed, err := a.S.Sealer.SealFor(ctx, crypto.PurposeVerifyQuestion, plain, questionAAD(id))
		crypto.Zero(plain)
		if err != nil {
			return err
		}
		list = append(list, prepared{id: id, kind: kind, scope: scope, enc: sealed.Pack()})
	}
	err := db.InTx(ctx, a.S.DB, func(tx pgx.Tx) error {
		if err := modelsExist(ctx, tx, scopes); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM verification_questions WHERE set_version = $1)`, b.SetVersion).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return httpx.Conflict("题集版本已存在（版本登记后不可修改，请用新版本号）")
		}
		for _, p := range list {
			if _, err := tx.Exec(ctx, `INSERT INTO verification_questions (id, set_version, kind, model_scope, payload_enc, status) VALUES ($1, $2, $3, $4, $5, 1)`,
				p.id, b.SetVersion, p.kind, p.scope, p.enc); err != nil {
				return err
			}
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "verification.question_set_create", ObjectType: "verification_question_set", ObjectID: b.SetVersion,
			After: map[string]any{"questions": len(list), "model_scope": scopes}})
	})
	if err != nil {
		return err
	}
	return a.writeSet(ctx, w, b.SetVersion, http.StatusCreated)
}

func (a *API) writeSet(ctx context.Context, w http.ResponseWriter, set string, status int) error {
	rows, err := a.S.DB.Query(ctx, `SELECT id, kind, model_scope, status, created_at FROM verification_questions WHERE set_version = $1 ORDER BY id`, set)
	if err != nil {
		return err
	}
	defer rows.Close()
	v := QuestionSetView{SetVersion: set, Counts: map[string]int64{}, ModelScope: []string{}, Questions: []QuestionMeta{}}
	for rows.Next() {
		var id int64
		var kind, st int16
		var scope []string
		var created time.Time
		if err := rows.Scan(&id, &kind, &scope, &st, &created); err != nil {
			return err
		}
		if v.CreatedAt.IsZero() || created.Before(v.CreatedAt) {
			v.CreatedAt = created.UTC()
		}
		code := "enabled"
		if st == 1 {
			v.Enabled++
			v.Counts[enum.QuestionKind(kind).Code()]++
		} else {
			code = "disabled"
			v.Disabled++
		}
		if scope == nil {
			scope = []string{}
		}
		for _, m := range scope {
			if !contains(v.ModelScope, m) {
				v.ModelScope = append(v.ModelScope, m)
			}
		}
		v.Questions = append(v.Questions, QuestionMeta{ID: ids.Format(ids.Question, id), Kind: enum.QuestionKind(kind), ModelScope: scope, Status: code, CreatedAt: created.UTC()})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.WriteJSON(w, status, v)
	return nil
}

func (a *API) setQuestionStatus(w http.ResponseWriter, r *http.Request, b baselineBody) error {
	var st int16
	switch b.Status {
	case "enabled":
		st = 1
	case "disabled":
		st = 2
	default:
		return httpx.BadRequest("status 只能是 enabled 或 disabled")
	}
	if len(b.QuestionIDs) == 0 || len(b.QuestionIDs) > 500 {
		return httpx.BadRequest("question_ids 为 1–500 个")
	}
	var idList []int64
	for _, s := range b.QuestionIDs {
		id, err := ids.Parse(ids.Question, s)
		if err != nil {
			return httpx.BadRequest("question_ids 含不合法的 ID")
		}
		idList = append(idList, id)
	}
	ctx := r.Context()
	var sets []string
	err := db.InTx(ctx, a.S.DB, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `UPDATE verification_questions SET status = $2 WHERE id = ANY ($1) RETURNING set_version`, idList, st)
		if err != nil {
			return err
		}
		n := 0
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				rows.Close()
				return err
			}
			n++
			if !contains(sets, s) {
				sets = append(sets, s)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if n != len(idList) {
			return httpx.NotFound("部分题目不存在")
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "verification.question_status", ObjectType: "verification_question_set",
			ObjectID: strings.Join(sets, ","), After: map[string]any{"question_ids": b.QuestionIDs, "status": b.Status}})
	})
	if err != nil {
		return err
	}
	return a.writeSet(ctx, w, sets[0], http.StatusOK)
}

func itoa(i int) string { return strconv.Itoa(i) }
