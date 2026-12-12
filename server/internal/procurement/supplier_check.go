package procurement

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 供应商入驻审核预检。
//
// 保留人工（照词元所「申报 → 平台审核 → 签约」）：运营初审 + 财务复核两人制不变，系统只做两件事：
//
//	① 核对清单：checkFull 的硬条件在提交时就逐项跑完（不过的提交即拦截，原有）；审核抽屉顶部再按实时数据列一份清单——
//	   企业实名有效、卖出能力正常、对公收款账户已验证、引用挂牌在售且验真通过、承诺 RPM / TPM 不超挂牌限速、营业执照已上传、
//	   你（当前员工）与申请人不在同一关联组。每项绿 / 黄 / 红并写数据来源；全绿时「初审通过 / 复核通过」为主按钮并预填意见。
//	   黄项（收款账户未验证、挂牌在验真中或已暂停）不挡提交与审核，但不是全绿，要人判断。
//	② 资料变更只改联系人（姓名、角色、电话、邮箱）的：提交即由系统直接生效（档案版本 +1，只换联系人），不经两人审核；
//	   改了价格、付款方式、税率、资产行、资质、介绍、供应商类型（开票主体随企业实名，不在表单里）的照旧两人审核。
//	   内置，原开关 auto_supplier_contact_change 已删除（多人模式下仍走两人审核）。同一供应商 7 天内被系统直接生效 3 次后，第 4 次起转人工。
//	   联系人变更对供应商没有不利结论，不开放人工复核申请。
var ruleContactChange = automation.Define(automation.Rule{Name: "supplier_application.contact_change", Version: 1, Desc: "供应商资料变更仅涉及联系人（姓名、电话、邮箱）时，提交即生效，无需两人审核。",
	Label: "供应商资料变更只改联系人直接生效"})

// appChecklist 按实时数据给申请列核对清单；viewer 为当前员工（0 = 不判断回避）。
func (s *Service) appChecklist(ctx context.Context, tx pgx.Tx, a *App, viewer int64, now time.Time) (*Checklist, error) {
	c := &Checklist{Items: []CheckItem{}, CheckedAt: now}
	var kyc int16
	if err := tx.QueryRow(ctx, `SELECT kyc_type FROM users WHERE id = $1`, a.UserID).Scan(&kyc); err != nil {
		return nil, err
	}
	var company string
	err := tx.QueryRow(ctx, `SELECT real_name FROM identity_verifications WHERE user_id = $1 AND kind = $2 AND status = $3
		ORDER BY decided_at DESC NULLS LAST, id DESC LIMIT 1`, a.UserID, enum.IdentityEnterprise, enum.KYCApproved).Scan(&company)
	if err != nil && !db.IsNoRows(err) {
		return nil, err
	}
	switch {
	case kyc != enum.KYCEnterprise:
		c.add("kyc", "企业实名", CheckFail, "申请人当前不是企业实名", "实名认证")
	case company != "":
		c.add("kyc", "企业实名", CheckPass, "企业实名有效："+company, "实名认证")
	default:
		c.add("kyc", "企业实名", CheckPass, "企业实名有效", "实名认证")
	}
	ok, err := asset.SellerMayList(ctx, tx, a.UserID)
	if err != nil {
		return nil, err
	}
	if ok {
		c.add("seller", "卖出能力", CheckPass, "卖出能力正常", "卖家档案")
	} else {
		c.add("seller", "卖出能力", CheckFail, "卖出能力未开通、已冻结或账号禁用", "卖家档案")
	}
	if err := hasPayoutAccount(ctx, tx, a.UserID); err != nil {
		c.add("payout", "对公收款账户", CheckWarn, "还没有已验证的对公收款账户（发起采购单前必须有）", "收款账户")
	} else {
		c.add("payout", "对公收款账户", CheckPass, "已有已验证的对公收款账户", "收款账户")
	}
	// 资产行：在售且验真通过、承诺容量不超限速
	notLive, overCap, bad := []string{}, []string{}, []string{}
	for i, l := range a.Form.Lines {
		ll, err := loadLineListing(ctx, tx, l.ListingID)
		if err != nil {
			return nil, err
		}
		if ll == nil || ll.Seller != a.UserID || ll.IsPO || !ll.AssetAlive {
			bad = append(bad, fmt.Sprintf("第 %d 行", i+1))
			continue
		}
		if ll.Status != enum.ListingListed || ll.Verify != enum.VerifyVerified {
			notLive = append(notLive, fmt.Sprintf("第 %d 行 %s（%s）", i+1, ll.Model, listingStateText(ll.Status, ll.Verify)))
		}
		if l.RPM > ll.RPMLimit || l.TPM > ll.TPMLimit {
			overCap = append(overCap, fmt.Sprintf("第 %d 行 %s（承诺 RPM %d / TPM %d，挂牌限速 %d / %d）", i+1, ll.Model, l.RPM, l.TPM, ll.RPMLimit, ll.TPMLimit))
		}
	}
	switch {
	case len(a.Form.Lines) == 0:
		c.add("listings", "引用挂牌", CheckFail, "没有可供应资产", "申请资产行")
	case len(bad) > 0:
		c.add("listings", "引用挂牌", CheckFail, strings.Join(bad, "、")+"不是申请人的开放挂牌或资产已删除", "挂牌")
	case len(notLive) > 0:
		c.add("listings", "引用挂牌", CheckWarn, "不在售或验真未通过："+strings.Join(notLive, "；"), "挂牌状态、验真结果")
	default:
		c.add("listings", "引用挂牌", CheckPass, fmt.Sprintf("%d 个挂牌都在售且验真通过", len(a.Form.Lines)), "挂牌状态、验真结果")
	}
	if len(overCap) > 0 {
		c.add("capacity", "承诺容量", CheckFail, "超过挂牌限速："+strings.Join(overCap, "；"), "挂牌限速")
	} else if len(a.Form.Lines) > 0 {
		c.add("capacity", "承诺容量", CheckPass, "承诺 RPM / TPM 都不超过挂牌限速", "挂牌限速")
	}
	lic, legal := false, false
	for _, f := range a.Form.QualFiles {
		lic = lic || f.Kind == "business_license"
		legal = legal || f.Kind == "legal_id"
	}
	switch {
	case !lic:
		c.add("quals", "资质材料", CheckFail, "没有营业执照", "资质材料")
	case legal:
		c.add("quals", "资质材料", CheckPass, "营业执照、法人证件已上传", "资质材料")
	default:
		c.add("quals", "资质材料", CheckPass, "营业执照已上传（法人证件选填，未传）", "资质材料")
	}
	if viewer != 0 {
		hits, err := relatedStaff(ctx, tx, s.d.Hasher, a.UserID, []int64{viewer}, now)
		if err != nil {
			return nil, err
		}
		rel := false
		for _, h := range hits {
			rel = rel || h.StaffID == viewer
		}
		single := approval.SingleAdmin(ctx, tx)
		switch {
		case rel && single:
			c.add("related", "关联回避", CheckWarn, "与申请人存在关联关系，请在审核意见中说明", "关联账户组")
		case rel:
			c.add("related", "关联回避", CheckFail, "您与申请人存在关联关系，须回避", "关联账户组")
		default:
			c.add("related", "关联回避", CheckPass, "与申请人无关联关系", "关联账户组")
		}
		if !single && a.Status == enum.SupplierAppPendingReview && a.InitialBy != nil && *a.InitialBy == viewer {
			c.add("separation", "职责分离", CheckFail, "您已完成初审，复核须由其他人员完成", "申请时间线")
		}
	}
	c.finish("系统核对清单全部通过（%d 项），资料与实时数据一致")
	return c, nil
}

func listingStateText(st, verify int16) string {
	switch {
	case st == enum.ListingVerifying:
		return "验真中"
	case st == enum.ListingPendingReview:
		return "待审核"
	case st == enum.ListingPaused:
		return "已暂停"
	case verify != enum.VerifyVerified:
		return "验真未通过"
	}
	return "未在售"
}

// GET /api/admin/supplier-applications/{id}/checklist（审核抽屉顶部的核对清单，按当前登录员工判断回避）
func (s *Service) handleAppChecklist(w http.ResponseWriter, r *http.Request) error {
	st, err := staffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.SupplierApp)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var out *Checklist
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		a, err := GetApp(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if a.Status == enum.SupplierAppDraft && a.SubmittedAt == nil {
			return httpx.NotFound("供应商申请不存在（草稿只有供应商自己能看）")
		}
		out, err = s.appChecklist(ctx, tx, a, st.ID, s.now())
		return err
	})
	if err != nil {
		return mapErr(err)
	}
	httpx.OK(w, out)
	return nil
}

// contactOnly 报告资料变更申请 f（已按 checkFull 规范化）与当前档案相比是否只改了联系人。
func contactOnly(prof *ProfileDTO, f AppForm) bool {
	if prof == nil {
		return false
	}
	a, b := prof.form, f
	a.Contacts, b.Contacts = nil, nil
	if a.QualFiles == nil {
		a.QualFiles = []AppFile{}
	}
	if b.QualFiles == nil {
		b.QualFiles = []AppFile{}
	}
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && string(x) == string(y) && string(jsonb(prof.Contacts)) != string(jsonb(f.Contacts))
}

// autoContactChange 是提交资料变更时的第 ②条：只改联系人的直接生效。返回是否已生效（调用方据此不再转待初审）。
func (s *Service) autoContactChange(ctx context.Context, tx pgx.Tx, a *App, f AppForm, now time.Time) (bool, error) {
	if a.Kind != enum.SupplierAppChange {
		return false, nil
	}
	prof, err := loadProfile(ctx, tx, a.UserID)
	if err != nil {
		return false, err
	}
	if !contactOnly(prof, f) {
		return false, nil
	}
	act := automation.Action{Rule: ruleContactChange, ObjectType: "supplier_application", ObjectID: ids.Format(ids.SupplierApp, a.ID),
		RepeatKey: "supplier:" + ids.Format(ids.User, a.UserID), UserID: a.UserID, AuditAction: "supplier_application.auto_approve",
		Basis: map[string]any{"changed": []string{"contacts"}, "profile_version": prof.Version, "contacts_before": len(prof.Contacts), "contacts_after": len(f.Contacts)}}
	info, err := automation.Repeated(ctx, tx, s.settings(), ruleContactChange, act.RepeatKey, now)
	if err != nil {
		return false, err
	}
	if info.Over() {
		if err := automation.Escalate(ctx, tx, act, info, now); err != nil {
			return false, err
		}
		return false, appEvent(ctx, tx, a.ID, "auto_repeat", 0, 0, enum.ActorSystem, 0,
			fmt.Sprintf("7 天内已有 %d 次联系人变更由系统直接生效（反复出现），这次转人工审核", info.Count))
	}
	var ver int
	if err := tx.QueryRow(ctx, `UPDATE supplier_profiles SET contacts = $2, app_id = $3, version = version + 1, updated_at = now() WHERE user_id = $1 RETURNING version`,
		a.UserID, jsonb(f.Contacts), a.ID).Scan(&ver); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE supplier_applications SET review_at = $2, review_note = $3, profile_version = $4, auto_rule = $5 WHERE id = $1`,
		a.ID, now, "只改联系人，系统直接生效", ver, ruleContactChange.Name); err != nil {
		return false, err
	}
	if err := setAppStatus(ctx, tx, a, enum.SupplierAppApproved, "approved", enum.ActorSystem, 0, "只改联系人，系统直接生效（不经两人审核）"); err != nil {
		return false, err
	}
	if err := s.notifyApp(ctx, tx, a, "供应商联系人已更新", fmt.Sprintf("你的供应商资料变更 %s 只改了联系人，已直接生效（档案第 %d 版）。", a.No, ver)); err != nil {
		return false, err
	}
	act.After = map[string]any{"status": enum.SupplierAppStatus(enum.SupplierAppApproved), "profile_version": ver}
	_, err = automation.Done(ctx, tx, act, now)
	return err == nil, err
}
