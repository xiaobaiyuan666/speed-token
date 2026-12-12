package signing

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/httpx"
)

// 敏感个人信息单独同意（个人信息保护法第 28、29 条）：场景、当前同意文本版本与服务端强制校验。
//
// 记录：POST /api/console/account/sensitive-consents（account）写 sensitive_pi_consents。
// 强制：实名提交（kyc：POST /api/console/account/kyc）与收款账户添加 / 修改账号信息
// （settlement：POST /api/console/sell/payout-accounts、PATCH 改户名 / 账号 / 开户行 / 类型）先调 RequireSensitiveConsent，
// 没有有效同意返回 403 sensitive_consent_required（next = sensitive_consent），前端据此重新弹出同意弹窗。
//
// 「有效」取严格口径：该用户该场景最新一条记录 ① 未撤回（withdrawn = false）② 版本等于服务端当前版本
// ③ 记录时间在 ConsentWindow（30 分钟）以内。不采用「同版本同意过一次即长期有效」：第 29 条要求的是针对该次处理的单独同意，
// 弹窗是在提交前当场展示的（收款账户每次添加 / 修改都要同意一次），30 分钟足够填完表单，又不会让很久以前的一次点击替代本次同意。
// 实名补充资料（POST .../kyc/{id}/supplement）属于同一次申请的延续，沿用提交时的同意，不另行校验。

// 敏感个人信息单独同意的场景（sensitive_pi_consents.scene）。
const (
	ConsentSceneKYC    int16 = 1 // 实名认证（身份证件号码、证件影像、法定代表人证件）
	ConsentScenePayout int16 = 2 // 收款账户（银行账号）
)

// ConsentVersions 是各场景当前的同意文本版本，须与前端 web/src/utils/legal.ts 的 SENSITIVE_CONSENT[*].version 一致；
// 前端改弹窗文案时换版本号，这里同步换（旧版本的同意记录随即不再放行提交）。
var ConsentVersions = map[int16]string{
	ConsentSceneKYC:    "spi-kyc-20261128",
	ConsentScenePayout: "spi-payout-20261118",
}

// ConsentWindow 是一次单独同意放行提交的有效时长（取严格口径，见包内说明）。
const ConsentWindow = 30 * time.Minute

// ConsentRequired 是缺少有效单独同意时的错误（403 sensitive_consent_required，next = sensitive_consent）。
func ConsentRequired(scene int16) *httpx.Error {
	what := "实名认证所需的身份证件信息"
	if scene == ConsentScenePayout {
		what = "收款账户的银行账号"
	}
	return httpx.E(httpx.CodeSensitiveConsentRequired, "提交前请先阅读并单独同意平台处理你的"+what+"（敏感个人信息），同意后再提交").WithNext("sensitive_consent")
}

// RequireSensitiveConsent 校验 userID 在 scene 下有有效的单独同意（未撤回、当前版本、ConsentWindow 内），没有则返回 ConsentRequired。
func RequireSensitiveConsent(ctx context.Context, q db.Querier, userID int64, scene int16, now time.Time) error {
	var (
		ver       string
		withdrawn bool
		at        time.Time
	)
	err := q.QueryRow(ctx, `SELECT version, withdrawn, consented_at FROM sensitive_pi_consents
		WHERE user_id = $1 AND scene = $2 ORDER BY consented_at DESC, id DESC LIMIT 1`, userID, scene).Scan(&ver, &withdrawn, &at)
	if db.IsNoRows(err) {
		return ConsentRequired(scene)
	}
	if err != nil {
		return err
	}
	if withdrawn || ver != ConsentVersions[scene] || now.Sub(at) > ConsentWindow {
		return ConsentRequired(scene)
	}
	return nil
}
