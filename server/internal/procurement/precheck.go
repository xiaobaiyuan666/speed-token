package procurement

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/pricing"
)

// 采购单审批「系统预检」与入驻审核「核对清单」共用的清单结构。
//
// 预检只读、只给结论，不改审批链：「按预检通过」仍是复核人 / 审批人自己点（调原来的复核、审批接口），
// 复核人 ≠ 发起人、审批人 ≠ 发起人和复核人、关联回避照旧由原接口校验。

// 清单项状态。
const (
	CheckPass = "pass" // 绿
	CheckWarn = "warn" // 黄：要人看一眼（不挡）
	CheckFail = "fail" // 红：不满足（原接口会拦的，或明显不该通过）
	CheckInfo = "info" // 只是信息
)

// CheckItem 是清单的一项。
type CheckItem struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Status string `json:"status"`
	Detail string `json:"detail"`
	Source string `json:"source"` // 数据来源（给人核对用）
}

// Checklist 是一份清单。AllPass = 没有黄、红项。
type Checklist struct {
	Items       []CheckItem `json:"items"`
	AllPass     bool        `json:"all_pass"`
	SuggestNote string      `json:"suggest_note"` // 全绿时预填的意见
	CheckedAt   time.Time   `json:"checked_at"`
}

func (c *Checklist) add(key, label, status, detail, source string) {
	c.Items = append(c.Items, CheckItem{Key: key, Label: label, Status: status, Detail: detail, Source: source})
}

func (c *Checklist) finish(passNote string) {
	c.AllPass = true
	for _, it := range c.Items {
		if it.Status == CheckWarn || it.Status == CheckFail {
			c.AllPass = false
		}
	}
	if c.AllPass {
		n := 0
		for _, it := range c.Items {
			if it.Status == CheckPass {
				n++
			}
		}
		c.SuggestNote = fmt.Sprintf(passNote, n)
	}
}

func yuanText(v int64) string { return "¥" + money.FormatYuan(money.Micros(v), 2) }

// GET /api/admin/purchase-orders/{id}/precheck（财务复核、超管审批页顶部的系统预检；按当前登录的员工判断回避与职责分离）
func (s *Service) handlePrecheck(w http.ResponseWriter, r *http.Request) error {
	st, err := staffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.PurchaseOrder)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var out *Checklist
	// 关联判断会刷新关联组节点（有写），放在事务里
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		p, err := GetPO(ctx, tx, id, false)
		if err != nil {
			return err
		}
		out, err = s.precheck(ctx, tx, p, st, s.now())
		return err
	})
	if err != nil {
		return mapErr(err)
	}
	httpx.OK(w, out)
	return nil
}

func (s *Service) precheck(ctx context.Context, tx pgx.Tx, p *PO, st staff, now time.Time) (*Checklist, error) {
	c := &Checklist{Items: []CheckItem{}, CheckedAt: now}
	items, err := Items(ctx, tx, p.ID)
	if err != nil {
		return nil, err
	}
	// 1. 采购价对比参考价 / 指导价
	above, noRef := []string{}, 0
	lines := []string{}
	for _, it := range items {
		m, err := pricing.LoadModel(ctx, tx, it.ModelCode)
		if err != nil {
			return nil, err
		}
		line := fmt.Sprintf("%s 采购价 输入 %s / 输出 %s", it.ModelCode, money.FormatUnitPrice(it.Cost.In), money.FormatUnitPrice(it.Cost.Out))
		if m.Ref.In > 0 && m.Ref.Out > 0 {
			line += fmt.Sprintf("，官方参考价 %s / %s（%.0f%% / %.0f%%）", money.FormatUnitPrice(m.Ref.In), money.FormatUnitPrice(m.Ref.Out),
				float64(it.Cost.In)*100/float64(m.Ref.In), float64(it.Cost.Out)*100/float64(m.Ref.Out))
			if it.Cost.In > m.Ref.In || it.Cost.Out > m.Ref.Out {
				above = append(above, it.ModelCode)
			}
		} else {
			noRef++
		}
		if m.GuideIn != nil && m.GuideOut != nil {
			line += fmt.Sprintf("，平台指导价 %s / %s", money.FormatUnitPrice(money.UnitPrice(*m.GuideIn)), money.FormatUnitPrice(money.UnitPrice(*m.GuideOut)))
		}
		lines = append(lines, line)
	}
	switch {
	case len(items) == 0:
		c.add("price", "采购价", CheckFail, "没有采购行", "采购行")
	case len(above) > 0:
		c.add("price", "采购价", CheckWarn, strings.Join(above, "、")+" 的采购价高于官方参考价，请核对报价依据；"+strings.Join(lines, "；"), "模型目录参考价、平台指导价（元 / 百万 token）")
	case noRef > 0:
		c.add("price", "采购价", CheckWarn, fmt.Sprintf("%d 个模型没有官方参考价，比不了；", noRef)+strings.Join(lines, "；"), "模型目录参考价、平台指导价（元 / 百万 token）")
	default:
		c.add("price", "采购价", CheckPass, "全部不高于官方参考价；"+strings.Join(lines, "；"), "模型目录参考价、平台指导价（元 / 百万 token）")
	}
	// 2. 等级
	g, err := supplierGrade(ctx, tx, p.SupplierID)
	if err != nil {
		return nil, err
	}
	gradeName := map[string]string{"preferred": "优选", "normal": "正常", "watch": "观察", "suspended": "暂停"}[g.Grade]
	switch g.small {
	case gradeSuspended:
		c.add("grade", "供应商等级", CheckFail, "卖家等级为「暂停」，不应继续采购", "卖家等级")
	case gradeWatch:
		// 观察不再要求复核意见，只提示口径（上限按系数、到期不顺延）
		c.add("grade", "供应商等级", CheckInfo, "卖家等级为「观察」：预付上限按等级系数计算，到期不自动顺延", "卖家等级")
	default:
		d := "卖家等级为「" + gradeName + "」"
		if g.IsNew {
			d += "（新卖家）"
		}
		c.add("grade", "供应商等级", CheckPass, d, "卖家等级")
	}
	// 3. 预付上限占用
	if p.Prepay() {
		srcs := make([]int64, 0, len(items))
		for _, it := range items {
			srcs = append(srcs, it.SourceListingID)
		}
		capV, daily, err := prepayCap(ctx, tx, s.d.Settings, srcs, now)
		if err != nil {
			return nil, err
		}
		factor := gradeFactorPPM(ctx, s.d.Settings, g)
		capV = applyFactor(capV, factor)
		other, err := unconsumedPrepay(ctx, tx, p.SupplierID, p.ID)
		if err != nil {
			return nil, err
		}
		used := other + p.PrepayTotal
		d := fmt.Sprintf("本单预付 %s + 其他生效单未消耗 %s = %s，上限 %s（等级系数 ×%.1f", yuanText(p.PrepayTotal), yuanText(other), yuanText(used), yuanText(capV), float64(factor)/1e6)
		if daily > 0 {
			d += "，近 30 天日均成交 " + yuanText(daily)
		} else {
			d += "，近 30 天没有成交，按新供应商首单上限"
		}
		d += "）"
		if capV > 0 {
			d += fmt.Sprintf("，占用 %.0f%%", float64(used)*100/float64(capV))
		}
		res := CheckPass
		if used > capV {
			res = CheckFail
		}
		c.add("prepay_cap", "预付上限占用", res, d, "近 30 天成交、卖家等级系数、其他采购单")
	} else {
		c.add("prepay_cap", "预付上限占用", CheckInfo, "后付月结，没有预付上限", "付款方式")
	}
	// 4. 关联命中（发起、修改、提交过的人）与当前员工回避
	hit, err := relatedHitOf(ctx, tx, p.ID)
	if err != nil {
		return nil, err
	}
	drafters, err := draftStaff(ctx, tx, p, 0)
	if err != nil {
		return nil, err
	}
	hits, err := relatedStaff(ctx, tx, s.d.Hasher, p.SupplierID, append(drafters, st.ID), now)
	if err != nil {
		return nil, err
	}
	me, others := false, 0
	for _, h := range hits {
		if h.StaffID == st.ID {
			me = true
		} else {
			others++
		}
	}
	// 单管理员模式：同一人起草与审批是允许的（实际拦截在 admin.go 的 approval.Self），这里不再判红
	single := approval.SingleAdmin(ctx, tx)
	switch {
	case me && single:
		c.add("related", "关联回避", CheckWarn, "与供应商存在关联关系，请在审批意见中说明", "关联账户组")
	case me:
		c.add("related", "关联回避", CheckFail, "您与供应商存在关联关系，须回避", "关联账户组")
	case hit != nil || others > 0:
		c.add("related", "关联回避", CheckWarn, "供应商与起草人员存在关联关系，须超管审批（审批意见必填）", "关联账户组")
	default:
		c.add("related", "关联回避", CheckPass, "供应商与起草人员、审批人员均无关联关系", "关联账户组")
	}
	// 5. 职责分离（复核人 / 审批人不能是起草人；审批人不能是复核人）
	if single {
		c.add("separation", "职责分离", CheckInfo, "单管理员模式", "采购单时间线")
	} else {
		sep := CheckPass
		sepNote := "您未起草、修改或提交本采购单"
		for _, id := range drafters {
			if id == st.ID {
				sep, sepNote = CheckFail, "本采购单由您起草或提交，不可复核或审批"
			}
		}
		if sep == CheckPass && p.ReviewedBy != nil && *p.ReviewedBy == st.ID {
			sep, sepNote = CheckFail, "您已完成复核，审批须由其他管理员完成"
		}
		c.add("separation", "职责分离", sep, sepNote, "采购单时间线")
	}
	// 6. 保证金要求
	dep, depReason, err := depositRequired(ctx, tx, s.d.Settings, p, items)
	if err != nil {
		return nil, err
	}
	if dep > 0 {
		c.add("deposit", "履约保证金", CheckInfo, fmt.Sprintf("%s，签署后要收保证金 %s", depReason, yuanText(dep)), "保证金规则")
	} else {
		c.add("deposit", "履约保证金", CheckInfo, "不要求保证金", "保证金规则")
	}
	// 7. 历史扣款（近 180 天该供应商已生效的质量扣款，不含系统转成的追偿）
	var n, sum int64
	if err := tx.QueryRow(ctx, `SELECT count(*), COALESCE(sum(amount), 0)::bigint FROM po_deductions WHERE supplier_id = $1 AND status = $2
		AND rule BETWEEN 1 AND 4 AND effective_at >= $3`, p.SupplierID, enum.PODedEffective, now.AddDate(0, 0, -180)).Scan(&n, &sum); err != nil {
		return nil, err
	}
	var open int64
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM po_deductions WHERE supplier_id = $1 AND status BETWEEN $2 AND $3`,
		p.SupplierID, enum.PODedPendingReview, enum.PODedAppealed).Scan(&open); err != nil {
		return nil, err
	}
	switch {
	case n == 0 && open == 0:
		c.add("deductions", "历史扣款", CheckPass, "近 180 天没有生效的质量扣款，也没有处理中的", "质量扣款单")
	default:
		c.add("deductions", "历史扣款", CheckWarn, fmt.Sprintf("近 180 天生效 %d 笔、合计 %s；处理中 %d 笔", n, yuanText(sum), open), "质量扣款单")
	}
	// 8. 收款账户
	if err := hasPayoutAccount(ctx, tx, p.SupplierID); err != nil {
		c.add("payout", "对公收款账户", CheckFail, "供应商没有已验证的对公收款账户", "收款账户")
	} else {
		c.add("payout", "对公收款账户", CheckPass, "已有已验证的对公收款账户", "收款账户")
	}
	c.finish("按系统预检通过（%d 项全部通过）")
	return c, nil
}
