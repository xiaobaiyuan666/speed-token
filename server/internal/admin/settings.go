package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/botwebhook"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
)

// 复核类设置、取值范围、枚举取值、中文名与分组都登记在 settings_registry.go，这里不再单列。

// readOnlyKeys 不能在这里改：权威值在别处（渠道配置由 channels.go 登记，只能在「渠道与站点」页签修改）。
var readOnlyKeys = map[string]string{}

// spendLogsRetentionDays 与引擎配置 maximum_spend_logs_retention_period（60 天）保持一致。
// 保留期 ≥ 争议期 + 观察期上限 + 对账单周期（31 天）+ 7 天。调大保留期后同步改这个常量。
const spendLogsRetentionDays = 60

// intRule 是整数型设置的取值范围（登记在 settingRegistry 的 Range）。
type intRule struct{ min, max int64 }

// ErrGuardNotConfigured 是护栏没配置时把模式改成 sample / always 的提示（管理端专用接口也用它）。
const ErrGuardNotConfigured = "阿里云 AI 安全护栏未配置，只能保持关闭"

// checkGuardMode 校验护栏模式：没配置护栏（Deps.GuardConfigured=false）时只能是 off。v 是 validateSetting 规范化后的 JSON。
func checkGuardMode(d *app.Deps, key string, v []byte) error {
	if key != settings.ContentSafetyGuardMode || d.GuardOK() {
		return nil
	}
	var mode string
	_ = json.Unmarshal(v, &mode)
	if mode != settings.GuardOff {
		return httpx.BadRequest(ErrGuardNotConfigured)
	}
	return nil
}

type settingDTO struct {
	Key            string            `json:"key"`
	Value          json.RawMessage   `json:"value"`
	DefaultValue   json.RawMessage   `json:"default_value"`
	Description    string            `json:"description"`
	RequiresReview bool              `json:"requires_review"`
	ReadOnly       bool              `json:"read_only"`
	UpdatedBy      *string           `json:"updated_by"`
	UpdatedAt      time.Time         `json:"updated_at"`
	PendingChange  *settingChangeDTO `json:"pending_change"`
	// 业务分组、中文名称；是否算「自动化开关」面板里的项，以及归到哪一条（Z… / T-xx，空 = 通用）
	Group      string `json:"group"`
	Label      string `json:"label"`
	Automation bool   `json:"automation"`
	AutoCode   string `json:"auto_code"`
}

type settingChangeDTO struct {
	ID              string              `json:"id"`
	Key             string              `json:"key"`
	OldValue        json.RawMessage     `json:"old_value"`
	NewValue        json.RawMessage     `json:"new_value"`
	Reason          string              `json:"reason"`
	Status          enum.ApprovalStatus `json:"status"`
	RequestedBy     *string             `json:"requested_by"`
	RequestedByName *string             `json:"requested_by_name"`
	RequestedAt     time.Time           `json:"requested_at"`
	ReviewedBy      *string             `json:"reviewed_by"`
	ReviewedAt      *time.Time          `json:"reviewed_at"`
	ReviewOpinion   *string             `json:"review_opinion"`
}

type settingRow struct {
	Key         string
	Value       []byte
	Default     []byte
	Description string
	UpdatedBy   *int64
	UpdatedAt   time.Time
}

// requiresReview 根据登记表中的 Review 字段判断修改此设置是否需要另一位超管复核。
// 没登记的键（登记表测试会拦下，正常不会出现）按复核类处理，宁严勿松。
func requiresReview(key string) bool {
	s, ok := settingSpecs[key]
	return !ok || s.Review
}

func loadSettings(ctx context.Context, q db.Querier, lock bool) (map[string]*settingRow, error) {
	sql := `SELECT key, value, COALESCE(default_value, value), COALESCE(description, ''), updated_by, updated_at FROM system_settings`
	if lock {
		sql += ` ORDER BY key FOR UPDATE`
	}
	rows, err := q.Query(ctx, sql)
	if err != nil {
		return nil, err
	}
	out := map[string]*settingRow{}
	_, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (struct{}, error) {
		var s settingRow
		if err := row.Scan(&s.Key, &s.Value, &s.Default, &s.Description, &s.UpdatedBy, &s.UpdatedAt); err != nil {
			return struct{}{}, err
		}
		utc(&s.UpdatedAt)
		out[s.Key] = &s
		return struct{}{}, nil
	})
	return out, err
}

var changeCols = `id, key, old_value, new_value, reason, status, requested_by, requested_at, reviewed_by, reviewed_at, review_opinion, ` + staffNameSQL("requested_by")

func scanChange(row pgx.Row) (settingChangeDTO, int64, error) {
	var c settingChangeDTO
	var id, reqBy int64
	var revBy *int64
	var oldV, newV []byte
	var status int16
	err := row.Scan(&id, &c.Key, &oldV, &newV, &c.Reason, &status, &reqBy, &c.RequestedAt, &revBy, &c.ReviewedAt, &c.ReviewOpinion, &c.RequestedByName)
	if err != nil {
		return c, 0, err
	}
	utc(&c.RequestedAt)
	utcp(&c.ReviewedAt)
	c.ID = ids.Format(kindSettingChange, id)
	c.OldValue, c.NewValue = rawOrNull(oldV), rawOrNull(newV)
	c.Status = enum.ApprovalStatus(status)
	c.RequestedBy = staffRef(reqBy)
	if revBy != nil {
		c.ReviewedBy = staffRef(*revBy)
	}
	return c, reqBy, nil
}

func (h *handler) settingsView(ctx context.Context, q db.Querier) ([]settingDTO, error) {
	all, err := loadSettings(ctx, q, false)
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT `+changeCols+` FROM setting_change_requests WHERE status = $1`, enum.ApprovalPending)
	if err != nil {
		return nil, err
	}
	pending := map[string]*settingChangeDTO{}
	_, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (struct{}, error) {
		c, _, err := scanChange(row)
		if err == nil {
			pending[c.Key] = &c
		}
		return struct{}{}, err
	})
	if err != nil {
		return nil, err
	}
	out := make([]settingDTO, 0, len(all))
	for _, s := range all {
		// 说明原文带内部编号与草稿措辞，展示前转成正式说明；分组、中文名、复核、自动化归类取登记表
		d := settingDTO{Key: s.Key, Value: rawOrNull(s.Value), DefaultValue: rawOrNull(s.Default), Description: settingDescription(s.Key, s.Description),
			RequiresReview: requiresReview(s.Key), UpdatedAt: s.UpdatedAt, PendingChange: pending[s.Key]}
		_, d.ReadOnly = readOnlyKeys[s.Key]
		if s.UpdatedBy != nil {
			d.UpdatedBy = staffRef(*s.UpdatedBy)
		}
		d.Group, d.Label = settingGroupOf(s.Key), settingLabelOf(s.Key)
		if sp := settingSpecs[s.Key]; sp != nil && sp.Auto {
			d.Automation, d.AutoCode = true, sp.Code
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// GET /api/admin/settings：items 带 group、label，另给 groups（分组顺序与中文名）。
func (h *handler) getSettings(w http.ResponseWriter, r *http.Request) error {
	items, err := h.settingsView(r.Context(), h.d.DB)
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"items": items, "groups": settingGroups})
	return nil
}

// jsonKind 返回 JSON 值的类型：bool、int、number、string、array、object、null。
func jsonKind(b []byte) string {
	b = bytes.TrimSpace(b)
	if len(b) == 0 {
		return "null"
	}
	switch b[0] {
	case 't', 'f':
		return "bool"
	case 'n':
		return "null"
	case '"':
		return "string"
	case '[':
		return "array"
	case '{':
		return "object"
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err == nil {
		if _, err := n.Int64(); err == nil {
			return "int"
		}
		return "number"
	}
	return "invalid"
}

// validateSetting 校验单个设置的新值，返回规范化后的 JSON。
func validateSetting(key string, def, val []byte) ([]byte, error) {
	if msg, ok := readOnlyKeys[key]; ok {
		return nil, httpx.BadRequest(settingName(key) + "：" + msg)
	}
	want, got := jsonKind(def), jsonKind(val)
	if got == "invalid" {
		return nil, httpx.BadRequest(settingName(key) + "的值格式不正确")
	}
	if want != got {
		return nil, httpx.BadRequest(settingName(key) + "的值应为" + kindName(want))
	}
	switch want {
	case "bool":
		var v bool
		_ = json.Unmarshal(val, &v)
		return json.Marshal(v)
	case "int":
		var v int64
		if err := json.Unmarshal(val, &v); err != nil {
			return nil, httpx.BadRequest(settingName(key) + "须为整数")
		}
		rule, ok := intRules[key]
		if !ok {
			rule = intRule{0, 1 << 62}
			if strings.HasSuffix(key, "_ppm") {
				rule.max = 1_000_000
			}
		}
		if v < rule.min || v > rule.max {
			return nil, httpx.BadRequest(settingName(key) + "的取值范围为 " + rangeText(key, rule))
		}
		return json.Marshal(v)
	case "string":
		if allowed, ok := enumRules[key]; ok {
			var v string
			_ = json.Unmarshal(val, &v)
			if !slices.Contains(allowed, v) {
				return nil, httpx.BadRequest(settingName(key) + "只能取 " + strings.Join(allowed, " / "))
			}
			return json.Marshal(v)
		}
	case "array":
		if key == settings.AllowedPorts {
			var ports []int
			if err := json.Unmarshal(val, &ports); err != nil || len(ports) == 0 {
				return nil, httpx.BadRequest(settingName(key) + "须为非空的端口号列表")
			}
			seen := map[int]bool{}
			for _, p := range ports {
				if p < 1 || p > 65535 || seen[p] {
					return nil, httpx.BadRequest(settingName(key) + "中的端口须在 1～65535 之间且不重复")
				}
				seen[p] = true
			}
			sort.Ints(ports)
			return json.Marshal(ports)
		}
	case "object":
		if key == settings.CompositePriceWeights {
			var wts map[string]int64
			dec := json.NewDecoder(bytes.NewReader(val))
			if err := dec.Decode(&wts); err != nil || len(wts) != 2 || wts["in"] <= 0 || wts["out"] <= 0 {
				return nil, httpx.BadRequest(settingName(key) + "须包含输入、输出两项权重，且均为正整数")
			}
			return json.Marshal(map[string]int64{"in": wts["in"], "out": wts["out"]})
		}
		if key == settings.OperatorEntityKey {
			return validOperatorEntity(val)
		}
		if key == settings.AgreementClausesKey {
			return validAgreementClauses(val)
		}
		if key == AdminModulesKey {
			return validAdminModules(val)
		}
		if key == "staff_notify_webhook" {
			// 群机器人真实发送，只接受官方机器人域名（生产 https），密钥不进设置（ST_STAFF_WEBHOOK_SECRET）
			var cfg struct {
				Kind string `json:"kind"`
				URL  string `json:"url"`
			}
			dec := json.NewDecoder(bytes.NewReader(val))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&cfg); err != nil {
				return nil, httpx.BadRequest(settingName(key) + "须包含机器人类型（企业微信、钉钉或飞书）与地址，不要填写密钥")
			}
			cfg.Kind, cfg.URL = strings.TrimSpace(cfg.Kind), strings.TrimSpace(cfg.URL)
			if err := botwebhook.Validate(cfg.Kind, cfg.URL, false); err != nil {
				return nil, httpx.BadRequest(settingName(key) + "：" + err.Error())
			}
			return json.Marshal(map[string]string{"kind": cfg.Kind, "url": cfg.URL})
		}
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, val); err != nil {
		return nil, httpx.BadRequest(settingName(key) + "的值格式不正确")
	}
	return buf.Bytes(), nil
}

func intOf(m map[string][]byte, key string) (int64, bool) {
	b, ok := m[key]
	if !ok {
		return 0, false
	}
	var v int64
	if err := json.Unmarshal(b, &v); err != nil {
		return 0, false
	}
	return v, true
}

// crossCheck 校验设置之间的约束（cand 为修改后的全集）。
func crossCheck(ctx context.Context, q db.Querier, cand map[string][]byte, changed map[string]bool) error {
	pair := func(lo, hi, msg string) error {
		if !changed[lo] && !changed[hi] {
			return nil
		}
		a, ok1 := intOf(cand, lo)
		b, ok2 := intOf(cand, hi)
		if ok1 && ok2 && a > b {
			return httpx.BadRequest(msg)
		}
		return nil
	}
	for _, c := range []struct{ lo, hi string }{
		{settings.HoldDaysDefault, settings.HoldDaysMax},
		{settings.RechargeMin, settings.FirstRechargeMax},
		{settings.RechargeMin, settings.RechargeMaxOnline},
		{settings.IncomeTransferMin, settings.IncomeTransferDailyMax},
	} {
		if err := pair(c.lo, c.hi, settingName(c.lo)+"不能大于"+settingName(c.hi)); err != nil {
			return err
		}
	}
	// 流式分段的重叠要小于首段与每段，每段加重叠不超过单次送检上限 2000 字
	if changed[settings.ContentSafetyStreamFirstChars] || changed[settings.ContentSafetyStreamSegmentChars] || changed[settings.ContentSafetyStreamOverlapChars] {
		first, ok1 := intOf(cand, settings.ContentSafetyStreamFirstChars)
		seg, ok2 := intOf(cand, settings.ContentSafetyStreamSegmentChars)
		ov, ok3 := intOf(cand, settings.ContentSafetyStreamOverlapChars)
		if ok1 && ok2 && ok3 && (ov >= first || ov >= seg || seg+ov > 2000) {
			return httpx.BadRequest(settingName(settings.ContentSafetyStreamOverlapChars) + "须小于" + settingName(settings.ContentSafetyStreamFirstChars) + "与" +
				settingName(settings.ContentSafetyStreamSegmentChars) + "，且每段字数加重叠字数不超过 2000")
		}
	}
	if err := checkOperatorConsistency(cand, changed); err != nil {
		return err
	}
	if changed[settings.HoldDaysMax] || changed[settings.DisputeWindowDays] {
		hmax, _ := intOf(cand, settings.HoldDaysMax)
		dwin, _ := intOf(cand, settings.DisputeWindowDays)
		if need := dwin + hmax + 31 + 7; need > spendLogsRetentionDays {
			return httpx.BadRequest(fmt.Sprintf("可发起争议天数 + 观察期上限天数 + 对账周期 31 天 + 7 天共 %d 天，超过调用日志保留期 %d 天；"+
				"须先由运维调大调用日志与计量记录的保留期", need, spendLogsRetentionDays))
		}
	}
	if changed[settings.HoldDaysMax] {
		hmax, _ := intOf(cand, settings.HoldDaysMax)
		var n int64
		if err := q.QueryRow(ctx, `SELECT count(*) FROM seller_profiles WHERE hold_days > $1`, hmax).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return httpx.Conflict(fmt.Sprintf("有 %d 个卖家的观察期天数大于 %d，先调整他们的卖家档案", n, hmax))
		}
	}
	return nil
}

type settingChangeReq struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

// singleAdminOpinion 是单管理员模式下复核类设置直接生效时，复核单上记的复核意见。
const singleAdminOpinion = "单管理员模式：发起人直接生效"

// supersededOpinion 是单管理员模式下遗留的待复核单被新的修改取代时记的意见。
const supersededOpinion = "单管理员模式：被新的修改取代（发起即生效，00 D84）"

// PUT /api/admin/settings {changes: [{key, value}], reason}
// 非复核类立即生效；复核类生成待复核单（同一键同时只有一张），由另一位超管复核后生效。
// 单管理员模式（approval_single_admin）开着时复核类也立即生效：照记一张已通过的复核单（复核人 = 发起人），审计带 single_admin。
func (h *handler) putSettings(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Changes []settingChangeReq `json:"changes"`
		Reason  string             `json:"reason"`
	}
	if err := httpx.ReadJSON(w, r, &req, 64<<10); err != nil {
		return err
	}
	reason, err := cleanReason(req.Reason, "修改原因")
	if err != nil {
		return err
	}
	if len(req.Changes) == 0 || len(req.Changes) > 100 {
		return httpx.BadRequest("每次修改的设置项须为 1～100 项")
	}
	ctx := r.Context()
	me := staffOf(r)
	var applied []string
	var created []settingChangeDTO
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		applied, created = nil, nil
		all, err := loadSettings(ctx, tx, true)
		if err != nil {
			return err
		}
		cand := map[string][]byte{}
		for k, s := range all {
			cand[k] = s.Value
		}
		changed := map[string]bool{}
		norm := map[string][]byte{}
		seen := map[string]bool{}
		for _, c := range req.Changes {
			if seen[c.Key] {
				return httpx.BadRequest("重复的设置项：" + settingName(c.Key))
			}
			seen[c.Key] = true
			s, ok := all[c.Key]
			if !ok {
				return httpx.BadRequest("设置项不存在，请刷新页面后重试")
			}
			v, err := validateSetting(c.Key, s.Default, c.Value)
			if err != nil {
				return err
			}
			if err := checkGuardMode(h.d, c.Key, v); err != nil {
				return err
			}
			if jsonEqual(v, s.Value) {
				continue
			}
			norm[c.Key], cand[c.Key], changed[c.Key] = v, v, true
		}
		if len(norm) == 0 {
			return httpx.BadRequest("没有变化：新值与当前值相同")
		}
		if err := crossCheck(ctx, tx, cand, changed); err != nil {
			return err
		}
		keys := make([]string, 0, len(norm))
		for k := range norm {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		// 单管理员模式开着时复核类设置也立即生效（同一人发起并复核，复核单照记、状态直接为已通过）
		single := approval.SingleAdmin(ctx, tx)
		for _, k := range keys {
			s := all[k]
			if requiresReview(k) && single {
				// 一个人只点一次——遗留的待复核单（关掉单管理员模式时发起的）被这次修改取代，记为驳回并写审计，不再要求先去复核
				if _, err := tx.Exec(ctx, `UPDATE setting_change_requests SET status = $3, reviewed_by = $4, reviewed_at = now(), review_opinion = $5
					WHERE key = $1 AND status = $2`, k, enum.ApprovalPending, enum.ApprovalRejected, me.SubjectID, supersededOpinion); err != nil {
					return err
				}
				id := ids.New()
				if _, err := tx.Exec(ctx, `INSERT INTO setting_change_requests (id, key, old_value, new_value, reason, status, requested_by,
					reviewed_by, reviewed_at, review_opinion) VALUES ($1, $2, $3, $4, $5, $6, $7, $7, now(), $8)`,
					id, k, s.Value, norm[k], reason, enum.ApprovalApproved, me.SubjectID, singleAdminOpinion); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE system_settings SET value = $2, updated_by = $3, updated_at = now() WHERE key = $1`,
					k, norm[k], me.SubjectID); err != nil {
					return err
				}
				applied = append(applied, k)
				if err := audit.Write(ctx, tx, audit.Entry{Action: "settings.update", ObjectType: "system_setting", ObjectID: k,
					Before: map[string]any{"value": json.RawMessage(s.Value)},
					After: map[string]any{"value": json.RawMessage(norm[k]), "reason": reason, "change_id": ids.Format(kindSettingChange, id),
						"requires_review": true, "single_admin": true}}); err != nil {
					return err
				}
				if err := approval.RecordOneStep(ctx, tx, "settings.change_review", "system_setting", k); err != nil {
					return err
				}
				continue
			}
			if requiresReview(k) {
				id := ids.New()
				_, err := tx.Exec(ctx, `INSERT INTO setting_change_requests (id, key, old_value, new_value, reason, status, requested_by)
					VALUES ($1, $2, $3, $4, $5, $6, $7)`, id, k, s.Value, norm[k], reason, enum.ApprovalPending, me.SubjectID)
				if db.IsUniqueViolation(err, "setting_change_requests_pending_uq") {
					return httpx.Conflict(k + " 已有待复核的修改，复核完成前不能再次发起")
				}
				if err != nil {
					return err
				}
				c, _, err := scanChange(tx.QueryRow(ctx, `SELECT `+changeCols+` FROM setting_change_requests WHERE id = $1`, id))
				if err != nil {
					return err
				}
				created = append(created, c)
				if err := audit.Write(ctx, tx, audit.Entry{Action: "settings.change_request", ObjectType: "system_setting", ObjectID: k,
					Before: map[string]any{"value": json.RawMessage(s.Value)},
					After:  map[string]any{"value": json.RawMessage(norm[k]), "reason": reason, "change_id": c.ID}}); err != nil {
					return err
				}
				continue
			}
			if _, err := tx.Exec(ctx, `UPDATE system_settings SET value = $2, updated_by = $3, updated_at = now() WHERE key = $1`,
				k, norm[k], me.SubjectID); err != nil {
				return err
			}
			applied = append(applied, k)
			if err := audit.Write(ctx, tx, audit.Entry{Action: "settings.update", ObjectType: "system_setting", ObjectID: k,
				Before: map[string]any{"value": json.RawMessage(s.Value)},
				After:  map[string]any{"value": json.RawMessage(norm[k]), "reason": reason}}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if h.d.Settings != nil && len(applied) > 0 {
		h.d.Settings.Invalidate()
	}
	items, err := h.settingsView(ctx, h.d.DB)
	if err != nil {
		return err
	}
	if applied == nil {
		applied = []string{}
	}
	if created == nil {
		created = []settingChangeDTO{}
	}
	httpx.OK(w, map[string]any{"items": items, "applied": applied, "pending_changes": created})
	return nil
}

func jsonEqual(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return bytes.Equal(a, b)
	}
	xa, _ := json.Marshal(x)
	ya, _ := json.Marshal(y)
	return bytes.Equal(xa, ya)
}

// GET /api/admin/settings/changes?status=&key=&page=&page_size=
func (h *handler) listSettingChanges(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	var a sqlArgs
	if v, ok, err := parseEnumQuery(r, "status", enum.ParseApprovalStatus); err != nil {
		return err
	} else if ok {
		a.add(`status = ?`, v)
	}
	if k := strings.TrimSpace(r.URL.Query().Get("key")); k != "" {
		a.add(`key = ?`, k)
	}
	ctx := r.Context()
	var total int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM setting_change_requests`+a.where(), a.args...).Scan(&total); err != nil {
		return err
	}
	lim, off := a.next(p.PageSize), a.next(p.Offset())
	rows, err := h.d.DB.Query(ctx, `SELECT `+changeCols+` FROM setting_change_requests`+a.where()+
		` ORDER BY requested_at DESC, id DESC LIMIT `+lim+` OFFSET `+off, a.args...)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (settingChangeDTO, error) {
		c, _, err := scanChange(row)
		return c, err
	})
	if err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(list, total, p))
	return nil
}

type reviewReq struct {
	Approve *bool  `json:"approve"`
	Opinion string `json:"opinion"`
}

func (rq *reviewReq) validate() (bool, string, error) {
	if rq.Approve == nil {
		return false, "", httpx.BadRequest("请选择复核结论（通过或驳回）")
	}
	op := strings.TrimSpace(rq.Opinion)
	if !*rq.Approve {
		var err error
		if op, err = cleanReason(rq.Opinion, "驳回意见"); err != nil {
			return false, "", err
		}
	} else if len([]rune(op)) > 500 {
		return false, "", httpx.BadRequest("复核意见不能超过 500 字")
	}
	return *rq.Approve, op, nil
}

// POST /api/admin/settings/changes/{id}/review {approve, opinion}：复核人不能是发起人；发起后该键被改过则不能通过。
func (h *handler) reviewSettingChange(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", kindSettingChange)
	if err != nil {
		return err
	}
	var req reviewReq
	if err := httpx.ReadJSON(w, r, &req, 4<<10); err != nil {
		return err
	}
	approve, opinion, err := req.validate()
	if err != nil {
		return err
	}
	ctx := r.Context()
	me := staffOf(r)
	var out settingChangeDTO
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		// 加锁顺序与 PUT 一致：先 system_settings，再待复核单（避免与并发的发起互相等待）
		all, err := loadSettings(ctx, tx, true)
		if err != nil {
			return err
		}
		c, reqBy, err := scanChange(tx.QueryRow(ctx, `SELECT `+changeCols+` FROM setting_change_requests WHERE id = $1 FOR UPDATE`, id))
		if db.IsNoRows(err) {
			return httpx.NotFound("待复核单不存在")
		}
		if err != nil {
			return err
		}
		if c.Status != enum.ApprovalStatus(enum.ApprovalPending) {
			return httpx.Conflict("该修改已复核过")
		}
		self := reqBy == me.SubjectID
		if self {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "复核人不能是发起人"), "settings.change_review", "system_setting", c.Key); err != nil {
				return err
			}
		}
		status := enum.ApprovalRejected
		if approve {
			cur := all[c.Key]
			if cur == nil || !jsonEqual(cur.Value, c.OldValue) {
				return httpx.Conflict("发起后该设置已被修改，请驳回后重新发起")
			}
			cand := map[string][]byte{}
			for k, s := range all {
				cand[k] = s.Value
			}
			v, err := validateSetting(c.Key, cur.Default, c.NewValue)
			if err != nil {
				return err
			}
			cand[c.Key] = v
			if err := crossCheck(ctx, tx, cand, map[string]bool{c.Key: true}); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE system_settings SET value = $2, updated_by = $3, updated_at = now() WHERE key = $1`,
				c.Key, v, me.SubjectID); err != nil {
				return err
			}
			status = enum.ApprovalApproved
		}
		if _, err := tx.Exec(ctx, `UPDATE setting_change_requests SET status = $2, reviewed_by = $3, reviewed_at = now(), review_opinion = NULLIF($4, '')
			WHERE id = $1`, id, status, me.SubjectID, opinion); err != nil {
			return err
		}
		action := "settings.change_reject"
		if approve {
			action = "settings.change_approve"
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: action, ObjectType: "system_setting", ObjectID: c.Key,
			Before: map[string]any{"value": c.OldValue},
			After: map[string]any{"value": c.NewValue, "change_id": c.ID, "opinion": opinion, "requested_by": c.RequestedBy,
				"single_admin": self}}); err != nil {
			return err
		}
		out, _, err = scanChange(tx.QueryRow(ctx, `SELECT `+changeCols+` FROM setting_change_requests WHERE id = $1`, id))
		return err
	})
	if err != nil {
		return err
	}
	if approve && h.d.Settings != nil {
		h.d.Settings.Invalidate()
	}
	httpx.OK(w, out)
	return nil
}
