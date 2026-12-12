package billing

import (
	"context"
	"net/http"
	"strconv"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/csvx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 买家用量明细 CSV 导出（报销、对账）。
// GET /api/console/buy/logs/export：筛选参数与 GET /api/console/buy/logs 完全相同（from、to、model、listing_id、api_key_id、
// seller_id、request_id、status、billing_state、client_request_id、tag、untagged、project_id；时间范围一次最长 31 天），不分页；只含买家本人、不含探针。
// 先 count(*)，超过 10 万行返回 400；否则按请求时间倒序流式写出（UTF-8 带 BOM）。金额按元保留 6 位（逐笔口径）。

// billingStateLabel 是导出里「计费状态」的中文。
var billingStateLabel = map[string]string{
	"charged": "已计费", "charged_platform": "已计费（平台计数）", "charged_estimated": "已计费（估算）",
	"failed": "未计费（失败）", "blocked": "未计费（拦截）", "probe": "平台承担（探针）",
}

var buyerLogsCSVHeader = []string{"请求 ID", "请求时间", "结束时间", "模型", "挂牌短码", "卖家", "自营", "API Key", "Key ID",
	"输入 tokens（不含缓存）", "输出 tokens", "缓存读 tokens", "缓存写 tokens", "费用（元）", "其中赠送余额抵扣（元）",
	"耗时（毫秒）", "首字延迟（毫秒）", "状态码", "计费状态", "错误码", "调用方式", "流式", "路由方式", "追踪号", "用量标签", "项目"}

func (s *Service) handleBuyerLogsExport(w http.ResponseWriter, r *http.Request) error {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	f, err := parseLogFilter(r, s.now())
	if err != nil {
		return err
	}
	f.userID = &uid
	f.excludeProbe = true
	if err := f.parseTrackFilter(r); err != nil { // 追踪号、用量标签（与列表同口径）
		return err
	}
	if err := f.parseProjectFilter(r); err != nil { // 项目（prj_… / none）
		return err
	}
	if v := r.URL.Query().Get("seller_id"); v != "" {
		sid, err := ids.Parse(ids.User, v)
		if err != nil {
			return httpx.BadRequest("seller_id 格式不对")
		}
		f.sellerID = &sid
	}
	ctx := r.Context()
	where, args := f.where()
	var n int64
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM usage_records u WHERE `+where, args...).Scan(&n); err != nil {
		return err
	}
	if err := csvx.CheckCap(n); err != nil {
		return err
	}
	rows, err := s.DB.Query(ctx, `SELECT `+logCols+logFrom+` WHERE `+where+
		` ORDER BY u.request_time DESC, u.id DESC LIMIT `+strconv.Itoa(csvx.MaxRows), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	stamp := csvx.FileStamp(s.now())
	cw := csvx.Start(w, "usage-logs-"+stamp+".csv", "用量明细_"+stamp+".csv", buyerLogsCSVHeader)
	for rows.Next() {
		x, err := scanLog(rows)
		if err != nil {
			cw.Fail()
			return nil
		}
		b := toBuyerLog(x)
		route := "智能路由"
		if b.RouteMode == "pinned" {
			route = "指定挂牌"
		}
		if err := cw.Row(csvx.Text(b.RequestID), csvx.Time(b.RequestTime), csvx.TimeP(b.EndedAt), csvx.Text(b.ModelCode),
			csvx.TextP(b.ListingShortCode), csvx.TextP(b.SellerName), csvx.Bool(b.SelfOperated), csvx.TextP(b.APIKeyName), strOrEmpty(b.APIKeyID),
			csvx.Int(b.InputTokens), csvx.Int(b.OutputTokens), csvx.Int(b.CacheReadTokens), csvx.Int(b.CacheWriteTokens),
			csvx.Yuan(b.CostMicros, 6), csvx.Yuan(x.PaidG, 6), csvx.IntP(b.DurationMs), csvx.IntP(b.TTFTMs), csvx.IntP(b.StatusCode),
			billingStateLabel[b.BillingState], csvx.TextP(b.ErrorCode), callTypeLabel(b.CallType), csvx.Bool(b.Stream), route,
			csvx.TextP(b.ClientRequestID), csvx.TextP(b.Tag), csvx.TextP(b.ProjectName)); err != nil {
			return nil // 客户端断开
		}
	}
	if rows.Err() != nil {
		cw.Fail()
		return nil
	}
	_ = cw.Close()
	return nil
}

func strOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func callTypeLabel(c enum.CallType) string {
	switch int16(c) {
	case enum.CallChat:
		return "OpenAI 兼容（/v1/chat/completions）"
	case enum.CallMessages:
		return "Anthropic 兼容（/v1/messages）"
	}
	return c.Code()
}

// ---- 管理端全局调用日志导出 ----
//
// GET /api/admin/logs/export：筛选与 GET /api/admin/logs 完全相同（from、to、user_id、seller_id、listing_id、api_key_id、model、request_id、
// status、billing_state、client_request_id、tag、untagged；时间范围一次最长 31 天），角色同列表（运营、财务、超管）。含探针（与列表一致）。
// 含买家 / 卖家用户 ID、客户端 IP 与平台服务费、卖家应结、引擎成本，与充值订单导出同一做法：先 count(*)（超 10 万行 400），
// 再写审计 usage_log.export（筛选条件与预计行数），审计写不进去就不导出；写完再记 usage_log.export_done（实际行数、是否完整）。

var adminLogsCSVHeader = []string{"请求 ID", "用量记录 ID", "请求时间", "结束时间", "买家 ID", "卖家 ID", "卖家", "自营", "模型", "挂牌短码",
	"API Key", "Key ID", "项目", "输入 tokens（不含缓存）", "输出 tokens", "缓存读 tokens", "缓存写 tokens", "买家费用（元）", "其中赠送余额抵扣（元）",
	"平台服务费（元）", "卖家应结（元）", "费率（ppm）", "引擎成本（元）", "耗时（毫秒）", "首字延迟（毫秒）", "状态码", "计费状态", "错误码",
	"调用方式", "流式", "路由方式", "追踪号", "用量标签", "客户端 IP", "客户端中断"}

func (s *Service) handleAdminLogsExport(w http.ResponseWriter, r *http.Request) error {
	f, err := s.parseAdminLogFilter(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	where, args := f.where()
	var n int64
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM usage_records u WHERE `+where, args...).Scan(&n); err != nil {
		return err
	}
	if err := csvx.CheckCap(n); err != nil {
		return err
	}
	filters := map[string]any{"from": f.from, "to": f.to}
	for k, v := range r.URL.Query() {
		if len(v) > 0 && v[0] != "" && k != "from" && k != "to" {
			filters[k] = v[0]
		}
	}
	if err := audit.Write(ctx, s.DB, audit.Entry{Action: "usage_log.export", ObjectType: "usage_record", ObjectID: "export",
		After: map[string]any{"filters": filters, "expected_rows": n}}); err != nil {
		return err
	}
	rows, err := s.DB.Query(ctx, `SELECT `+logCols+logFrom+` WHERE `+where+
		` ORDER BY u.request_time DESC, u.id DESC LIMIT `+strconv.Itoa(csvx.MaxRows), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	stamp := csvx.FileStamp(s.now())
	cw := csvx.Start(w, "admin-usage-logs-"+stamp+".csv", "调用日志_管理端_"+stamp+".csv", adminLogsCSVHeader)
	complete := true
	for rows.Next() {
		x, err := scanLog(rows)
		if err != nil {
			complete = false
			cw.Fail()
			break
		}
		b := toBuyerLog(x)
		route := "智能路由"
		if b.RouteMode == "pinned" {
			route = "指定挂牌"
		}
		var engine string
		if x.EngineCost != nil {
			engine = csvx.Yuan(*x.EngineCost, 6)
		}
		if err := cw.Row(csvx.Text(b.RequestID), ids.Format(ids.UsageRecord, x.ID), csvx.Time(b.RequestTime), csvx.TimeP(b.EndedAt),
			ids.Format(ids.User, x.UserID), strOrEmpty(fmtID(ids.User, x.SellerID)), csvx.TextP(b.SellerName), csvx.Bool(b.SelfOperated),
			csvx.Text(b.ModelCode), csvx.TextP(b.ListingShortCode), csvx.TextP(b.APIKeyName), strOrEmpty(b.APIKeyID), csvx.TextP(b.ProjectName),
			csvx.Int(b.InputTokens), csvx.Int(b.OutputTokens), csvx.Int(b.CacheReadTokens), csvx.Int(b.CacheWriteTokens),
			csvx.Yuan(b.CostMicros, 6), csvx.Yuan(x.PaidG, 6), csvx.Yuan(x.PlatformFee, 6), csvx.Yuan(x.SellerIncome, 6), csvx.Int(int64(x.FeePPM)), engine,
			csvx.IntP(b.DurationMs), csvx.IntP(b.TTFTMs), csvx.IntP(b.StatusCode), billingStateLabel[b.BillingState], csvx.TextP(b.ErrorCode),
			callTypeLabel(b.CallType), csvx.Bool(b.Stream), route, csvx.TextP(b.ClientRequestID), csvx.TextP(b.Tag), csvx.TextP(x.ClientIP),
			csvx.Bool(x.ClientDisconnect)); err != nil {
			complete = false
			break // 客户端断开
		}
	}
	if complete && rows.Err() != nil {
		complete = false
		cw.Fail()
	}
	_ = cw.Close()
	// 第二条记实际写出的行数与是否完整（尽力而为：文件已发出，失败不影响响应）
	_ = audit.Write(context.WithoutCancel(ctx), s.DB, audit.Entry{Action: "usage_log.export_done", ObjectType: "usage_record", ObjectID: "export",
		After: map[string]any{"rows": cw.Rows(), "complete": complete}})
	return nil
}
