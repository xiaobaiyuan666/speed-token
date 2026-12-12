package kyc

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/kycprovider"
)

// 实名自动核验。
//
// 为系统内置规则，没有开关：接了核验渠道（kycprovider.Live）就调，没接就不调（不发请求）、按「未调用核验渠道」转人工，人工只点一次。
// 个人：提交后（事务外）调核验渠道；核验一致 → 自动通过。
// 企业：调工商核验；企业名称、统一社会信用代码、法定代表人、登记状态（存续）四项一致，且经办人是法定代表人本人
//       （经办人姓名 = 法定代表人姓名，本账号已通过个人实名、姓名与证件号都与法定代表人一致——只看名字不算）→ 自动通过。
// 其余一律人工，原因写 manual_reason、比对差异写 provider_detail：未调用核验渠道（provider_not_called）、核验不一致（provider_failed）、
// 服务不可用（provider_unavailable）、经办人不是法定代表人（operator_not_legal，要看盖章授权书）。
// 关联检查命中只写进 provider_detail.related_hits 供参考，不再单独转人工（关联交易由风控按强信号另行处理）。
// 取消实名事后抽查（kyc_audits 只留历史，不再新增）。
// 同主体多账号拦截（otherApprovedSameSubject）照旧；系统自动通过记 auto_actions + 审计（规则名、版本、依据）。

// 新增的转人工原因。
const (
	ManualUnavailable      = "provider_unavailable"
	ManualOperatorNotLegal = "operator_not_legal"
)

// 抽查原因（kyc_audits.reason，只读历史）。
const (
	AuditAuto     int16 = 1 // 系统自动通过
	AuditOperator int16 = 2 // 经办人不是法定代表人、人工凭授权书通过
)

var (
	ruleIndividual = automation.Define(automation.Rule{Name: "kyc.individual_auto_pass", Version: 1, Desc: "个人实名经核验渠道（姓名与身份证号）核验一致的自动通过；未接入核验渠道时转人工审核，审核一次即生效。",
		Label: "个人实名核验一致自动通过"})
	ruleEnterprise = automation.Define(automation.Rule{Name: "kyc.enterprise_auto_pass", Version: 1, Desc: "企业实名经工商核验四项一致、经办人为已实名的法定代表人本人的自动通过；未接入核验渠道时转人工审核，审核一次即生效。",
		Label: "企业实名工商核验一致自动通过"})
)

func ruleFor(kind int16) automation.Rule {
	if kind == enum.IdentityEnterprise {
		return ruleEnterprise
	}
	return ruleIndividual
}

// verifyCall 是一次（事务外）调核验渠道的结果。
type verifyCall struct {
	called      bool // 接了核验渠道、真的调了
	unavailable bool // 渠道报错 / 超时 / 未接入
	errText     string
	res         kycprovider.Result
}

// enterpriseItems 是企业自动通过必须比对一致的四项。
var enterpriseItems = []string{"name", "uscc", "legal_person", "reg_status"}

// callProvider 只在接了核验渠道时调（kycprovider.Live）；没接 → 不调，不发任何请求，转人工。
func (h *handlers) callProvider(ctx context.Context, req kycprovider.Request) verifyCall {
	if !kycprovider.Live(h.d.KYC) {
		return verifyCall{res: kycprovider.Result{Provider: "none", Outcome: enum.ProviderNotCalled}}
	}
	v := h.d.KYC
	c := verifyCall{called: true}
	got, err := v.Verify(ctx, req)
	if got.Provider == "" {
		got.Provider = v.Name()
	}
	if err != nil {
		if h.d.Log != nil {
			h.d.Log.Warn("实名核验渠道不可用，转人工", "provider", got.Provider, "ref", req.Ref, "err", err)
		}
		c.unavailable, c.errText = true, providerErrText(err)
		c.res = kycprovider.Result{Provider: got.Provider, Outcome: enum.ProviderNotCalled}
		return c
	}
	switch got.Outcome {
	case enum.ProviderNotCalled, enum.ProviderPassed, enum.ProviderFailed:
	default:
		c.unavailable, c.errText = true, "实名核验服务暂不可用"
		c.res = kycprovider.Result{Provider: got.Provider, Outcome: enum.ProviderNotCalled}
		return c
	}
	got = normalizeResult(req.Kind, got)
	c.res = got
	return c
}

// providerErrText 把渠道错误换成管理端显示的业务文案；原始错误只写日志。
func providerErrText(err error) string {
	if errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "超时") {
		return "实名核验服务超时"
	}
	return "实名核验服务暂不可用"
}

// normalizeResult：渠道说「一致」但逐项里有不一致的，按不一致；企业必须四项都给出且一致才算一致。
func normalizeResult(kind int16, r kycprovider.Result) kycprovider.Result {
	if r.Outcome != enum.ProviderPassed {
		return r
	}
	if len(r.Checks) > 0 && !r.AllMatch() {
		r.Outcome = enum.ProviderFailed
		return r
	}
	if kind == enum.IdentityEnterprise {
		have := map[string]bool{}
		for _, c := range r.Checks {
			if c.Match {
				have[c.Item] = true
			}
		}
		for _, it := range enterpriseItems {
			if !have[it] {
				r.Outcome = enum.ProviderFailed
				if r.Note == "" {
					r.Note = "核验渠道没有给出企业名称、统一社会信用代码、法定代表人、登记状态四项比对"
				}
				return r
			}
		}
	}
	return r
}

// operatorCheck 是「经办人是不是法定代表人本人」的判断（企业）。
type operatorCheck struct {
	Match bool                `json:"match"`
	Items []kycprovider.Check `json:"items"`
}

// operatorIsLegal 判断企业实名的经办人是否法定代表人本人：经办人姓名 = 法定代表人姓名；本账号最近通过的那条个人实名
// 姓名与证件号哈希都与法定代表人一致，且这条仍有效，或只是因为升级企业实名（expire_reason=changed）才失效。只看名字不算。
// 这条之后又提交过别人（证件号不同）的个人实名的，哪怕被驳回，说明本账号最近声称的身份已不是这个人，旧记录不再算数；
// 同一主体换证被驳回的不影响（原记录仍生效）。抽查撤销（audit_revoked）、证件过期失效的也不算。
func operatorIsLegal(ctx context.Context, q db.Querier, uid int64, before time.Time, legalName, operatorName string, legalHash *string) (operatorCheck, error) {
	norm := func(s string) string { return strings.Join(strings.Fields(s), "") }
	oc := operatorCheck{}
	nameOK := legalName != "" && norm(legalName) == norm(operatorName)
	oc.Items = append(oc.Items, kycprovider.Check{Item: "operator_is_legal", Label: "经办人是法定代表人", Match: nameOK, Submitted: operatorName, Registered: legalName})
	var realName, idHash string
	var status int16
	var expire *string
	var switched bool
	err := q.QueryRow(ctx, `SELECT iv.real_name, iv.id_no_hash, iv.status, iv.expire_reason, EXISTS (SELECT 1 FROM identity_verifications o
			WHERE o.user_id = iv.user_id AND o.kind = iv.kind AND o.id_no_hash <> iv.id_no_hash AND o.submitted_at > iv.submitted_at AND o.submitted_at <= $5)
		FROM identity_verifications iv
		WHERE iv.user_id = $1 AND iv.kind = $2 AND iv.status IN ($3, $4) AND iv.submitted_at <= $5
		ORDER BY iv.decided_at DESC NULLS LAST, iv.id DESC LIMIT 1`, uid, enum.IdentityIndividual, enum.KYCApproved, enum.KYCExpired, before).
		Scan(&realName, &idHash, &status, &expire, &switched)
	has := err == nil && !switched && (status == enum.KYCApproved || (status == enum.KYCExpired && expire != nil && *expire == ExpireChanged))
	if err != nil && !db.IsNoRows(err) {
		return oc, err
	}
	oc.Items = append(oc.Items, kycprovider.Check{Item: "operator_kyc", Label: "本账号已通过个人实名", Match: has})
	nm := has && norm(realName) == norm(legalName)
	idm := has && legalHash != nil && idHash == *legalHash
	reg := ""
	if has {
		reg = MaskName(realName)
	}
	oc.Items = append(oc.Items,
		kycprovider.Check{Item: "operator_name", Label: "个人实名姓名与法定代表人一致", Match: nm, Submitted: MaskName(legalName), Registered: reg},
		kycprovider.Check{Item: "operator_id", Label: "个人实名证件号与法定代表人证件号一致", Match: idm})
	if legalHash == nil {
		oc.Items[len(oc.Items)-1].Submitted = "未填法定代表人证件号"
	}
	oc.Match = nameOK && has && nm && idm
	return oc, nil
}

// providerDetail 写进 identity_verifications.provider_detail（管理端显示比对差异与转人工原因）。
type providerDetail struct {
	Provider    string              `json:"provider"`
	Called      bool                `json:"called"`
	Unavailable bool                `json:"unavailable"`
	Error       string              `json:"error,omitempty"`
	Outcome     string              `json:"outcome"`
	Checks      []kycprovider.Check `json:"checks"`
	Note        string              `json:"note,omitempty"`
	Operator    *operatorCheck      `json:"operator,omitempty"`
	RelatedHits int                 `json:"related_hits"`
	Route       string              `json:"route"` // auto / manual
	Reason      string              `json:"reason,omitempty"`
	Rule        string              `json:"rule"`
	Version     int                 `json:"version"`
	At          time.Time           `json:"at"`
}

// routeIn 是转人工判断的输入。
type routeIn struct {
	kind         int16
	uid          int64
	submittedAt  time.Time
	legalName    string
	operatorName string
	legalHash    *string
	call         verifyCall
	hits         int // 关联检查命中数：只记进详情供参考，不决定转人工
}

// route 返回转人工原因（空 = 自动通过）与写库的详情。
func route(ctx context.Context, q db.Querier, in routeIn, now time.Time) (string, providerDetail, error) {
	rule := ruleFor(in.kind)
	d := providerDetail{Provider: in.call.res.Provider, Called: in.call.called, Unavailable: in.call.unavailable, Error: in.call.errText,
		Outcome: enum.ProviderResult(in.call.res.Outcome).Code(), Checks: in.call.res.Checks, Note: in.call.res.Note, RelatedHits: in.hits,
		Rule: rule.Name, Version: rule.Version, At: now}
	if d.Checks == nil {
		d.Checks = []kycprovider.Check{}
	}
	manual := ""
	if in.kind == enum.IdentityEnterprise {
		if in.call.called && in.call.res.Outcome == enum.ProviderPassed {
			oc, err := operatorIsLegal(ctx, q, in.uid, in.submittedAt, in.legalName, in.operatorName, in.legalHash)
			if err != nil {
				return "", d, err
			}
			d.Operator = &oc
		}
		switch {
		case !in.call.called:
			manual = ManualNotCalled
		case in.call.unavailable:
			manual = ManualUnavailable
		case in.call.res.Outcome == enum.ProviderNotCalled:
			manual = ManualNotCalled
		case in.call.res.Outcome == enum.ProviderFailed:
			manual = ManualFailed
		case d.Operator == nil || !d.Operator.Match:
			manual = ManualOperatorNotLegal
		}
	} else {
		switch {
		case !in.call.called:
			manual = ManualNotCalled
		case in.call.unavailable:
			manual = ManualUnavailable
		case in.call.res.Outcome == enum.ProviderNotCalled:
			manual = ManualNotCalled
		case in.call.res.Outcome == enum.ProviderFailed:
			manual = ManualFailed
		}
	}
	d.Route, d.Reason = "auto", manual
	if manual != "" {
		d.Route = "manual"
	}
	return manual, d, nil
}

func (d providerDetail) json() []byte {
	b, _ := json.Marshal(d)
	return b
}

// basis 是自动通过写进审计的依据。
func (d providerDetail) basis(kind int16) map[string]any {
	items := map[string]bool{}
	for _, c := range d.Checks {
		items[c.Item] = c.Match
	}
	b := map[string]any{"provider": d.Provider, "outcome": d.Outcome, "checks": items, "related_hits": d.RelatedHits, "kind": enum.IdentityKind(kind).Code()}
	if d.Operator != nil {
		b["operator_is_legal"] = d.Operator.Match
	}
	return b
}

// autoApproved 在自动通过的同一事务里记系统动作（auto_actions + 审计）。不再进事后抽查。
func (h *handlers) autoApproved(ctx context.Context, q db.Querier, r record, d providerDetail, now time.Time) error {
	ext := ids.Format(ids.IdentityVerify, r.ID)
	_, err := automation.Done(ctx, q, automation.Action{Rule: ruleFor(r.Kind), ObjectType: "identity_verification", ObjectID: ext,
		UserID: r.UserID, Basis: d.basis(r.Kind), AuditAction: "kyc.auto_approve",
		After: map[string]any{"user_id": ids.Format(ids.User, r.UserID), "provider": d.Provider, "status": "approved"}}, now)
	return err
}

// individualAuto 判断个人实名提交后会不会由系统自动核验（只看是否接了核验渠道，不看具体提交内容）。
func (h *handlers) individualAuto(ctx context.Context) bool {
	return kycprovider.Live(h.d.KYC) || h.faceLive(ctx)
}
