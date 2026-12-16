package risk

// 风控事件处理弹窗的一键操作、默认页签与排序（删除告警类批量「已知悉关闭」：告警类只通知、由系统自动关闭）。
//
//	GET  /api/admin/risk-events?view=review|alert|all&sort=severity
//	     view=review：系统已处置（暂停挂牌、暂停结算、拦截 Key）、待你复核；view=alert：只告警 / 仅记录的待复核（由系统自动关闭）
//	     sort=severity：按处置严重程度（暂停结算 > 拦截 Key > 暂停挂牌 > 告警 > 仅记录），同级先来先处理
//	POST /api/admin/risk-events/{id}/review {status, note, op?}：op 见 EventDTO.QuickOps，操作与结论同一事务

import (
	"context"
	"fmt"
	"net/http"

	"speedtoken/server/internal/apikey"
	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/risk/riskcore"
	"speedtoken/server/internal/settlement"
)

// 一键操作码。
const (
	OpUnpause    = "unpause"     // 解除暂停（系统暂停的挂牌复核后没问题）
	OpDelist     = "delist"      // 维持暂停并下架（按违规下架）
	OpPause      = "pause"       // 暂停该挂牌（告警类涉及在售挂牌）
	OpDisableKey = "disable_key" // 停用该 Key
)

// severitySQL 是处置严重程度排序（小的在前）。
const severitySQL = `CASE action WHEN 4 THEN 0 WHEN 5 THEN 1 WHEN 3 THEN 2 WHEN 2 THEN 3 ELSE 4 END`

// quickOps 按事件对象和系统处置给出可一键做的操作；只有待复核的事件才有。
// 挂牌：系统已暂停的给「维持暂停并下架 / 解除暂停」，只告警的给「暂停该挂牌 / 下架」；Key：「停用该 Key」。
// 解除暂停能不能做（卖家自己暂停、采购单管理的暂停等）由 asset 照单条接口判断，不行就整笔回滚并提示原因。
func quickOps(subject, action, status int16) []string {
	if status != enum.RiskPending {
		return []string{}
	}
	switch subject {
	case enum.SubjectListing:
		if action == enum.RiskPauseListing {
			return []string{OpDelist, OpUnpause}
		}
		return []string{OpPause, OpDelist}
	case enum.SubjectKey:
		return []string{OpDisableKey}
	}
	return []string{}
}

// runQuickOp 在调用方事务里做一键操作，返回挂牌模型（挂牌操作）与写进审计的操作结果。
func (s *Service) runQuickOp(ctx context.Context, tx db.Querier, e *EventDTO, op string, staffID int64, note string) (string, map[string]any, error) {
	allowed := false
	for _, o := range e.QuickOps {
		allowed = allowed || o == op
	}
	if !allowed {
		return "", nil, httpx.BadRequest("这条事件不能做这个操作")
	}
	reason := "风控事件 " + e.ID + "：" + note
	if len([]rune(reason)) > 500 {
		reason = string([]rune(reason)[:500])
	}
	now := s.Clock.Now()
	res := map[string]any{"subject_id": e.SubjectID}
	switch op {
	case OpUnpause, OpDelist, OpPause:
		var model string
		var err error
		switch op {
		case OpUnpause:
			model, err = asset.AdminUnpause(ctx, tx, e.subjectRaw, staffID, reason, now)
		case OpDelist:
			model, err = asset.AdminDelist(ctx, tx, e.subjectRaw, staffID, reason, now)
		default:
			model, err = asset.AdminForcePause(ctx, tx, e.subjectRaw, staffID, reason, now)
		}
		return model, res, err
	case OpDisableKey:
		uid, name, prefix, tail, changed, err := apikey.AdminDisable(ctx, tx, e.subjectRaw, reason)
		if err != nil {
			return "", nil, err
		}
		res["changed"] = changed
		if changed {
			// 停用是对买家不利的处置：站内信写明原因与恢复办法（买家可在 Key 列表重新启用，或联系平台）
			if _, err := notify.Send(ctx, tx, notify.Message{UserID: uid, Kind: notify.KindKeySpike, Title: "API Key 已被平台停用",
				Body: fmt.Sprintf("您的 API Key「%s」（%s…%s）因风控事件（%s）被平台停用。如确认为本人使用，可在「API Key」页面重新启用；如有疑问请联系平台。",
					name, prefix, tail, summaryOf(e.RuleCode)),
				Target: "/buy/keys", DedupeKey: "risk_disable:" + e.ID}); err != nil {
				return "", nil, err
			}
		}
		return "", res, nil
	}
	return "", nil, httpx.BadParam("op 取值不对")
}

// eventViewCond 是默认页签的条件（view=review / alert）；all 或空不加条件。
func eventViewCond(view string) (string, error) {
	switch view {
	case "", "all":
		return "", nil
	case "review":
		return `status = 1 AND (action IN (3, 4, 5) OR ` + riskcore.StreamReviewSQL + `)`, nil
	case "alert":
		return `status = 1 AND action IN (1, 2) AND NOT ` + riskcore.StreamReviewSQL, nil
	}
	return "", httpx.BadParam("view 取 review、alert 或 all")
}

// handleReviewEventOp 是 POST /api/admin/risk-events/{id}/review（带可选 op）；做了挂牌操作的提交后刷新行情。
func (s *Service) handleReviewEventOp(d *app.Deps) func(http.ResponseWriter, *http.Request) error {
	return func(w http.ResponseWriter, r *http.Request) error {
		staff, err := settlement.StaffOf(r)
		if err != nil {
			return err
		}
		id, err := httpx.PathID(r, "id", ids.RiskEvent)
		if err != nil {
			return err
		}
		var b struct {
			Status string `json:"status"`
			Note   string `json:"note"`
			Op     string `json:"op"`
		}
		if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
			return err
		}
		out, model, err := s.ReviewEventOp(r.Context(), staff.ID, id, b.Status, b.Note, b.Op)
		if err != nil {
			return err
		}
		if model != "" && d != nil {
			listingsync.RefreshMarket(r.Context(), d, model)
		}
		httpx.OK(w, out)
		return nil
	}
}
