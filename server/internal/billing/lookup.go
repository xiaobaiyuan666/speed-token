package billing

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 按请求 ID 查原因：GET /api/console/buy/lookup?request_id=。
// 先查用量记录（含转发前被拦截、未计费的），再查网关拒绝日志（鉴权阶段被拒、已认出 Key 的，保留 7 天）；
// 都没有时说明可能的原因（ID 不对、超过保留期、没带 Key 或 Key 不存在时认不出是谁的请求）。
// 另有 GET /api/console/buy/rejections：近 7 天拒绝日志列表（用量明细「被拦截」筛选下方单列）。

type lookupResp struct {
	Found       bool       `json:"found"`
	Source      string     `json:"source,omitempty"` // usage = 用量记录；rejection = 拒绝日志（Key 不可用，没进入转发）
	RequestID   string     `json:"request_id"`
	RequestTime *time.Time `json:"request_time,omitempty"`
	ModelCode   string     `json:"model_code,omitempty"`
	APIKeyID    *string    `json:"api_key_id,omitempty"`
	ListingID   *string    `json:"listing_id,omitempty"` // 用量记录走的挂牌（前端核对「卖家」筛选）
	APIKeyName  *string    `json:"api_key_name,omitempty"`
	StatusCode  *int16     `json:"status_code,omitempty"`
	Success     bool       `json:"success"`
	Billing     string     `json:"billing_state,omitempty"`
	ErrorCode   string     `json:"error_code,omitempty"`
	Message     string     `json:"message,omitempty"` // 拒绝日志里的网关原文（固定中文）；用量记录没有存原文
	Fix         string     `json:"fix,omitempty"`
	Help        string     `json:"help,omitempty"`
	Repeat      int        `json:"repeat_count,omitempty"`
	Hint        string     `json:"hint,omitempty"` // 没查到时的说明
	// 按买家自带追踪号（X-Request-Id）也能查：matched_by = client_request_id 时 platform_request_id 是平台请求 ID，
	// client_match_count 是同一追踪号的记录条数（买家可能复用追踪号；多于 1 条时到调用日志按追踪号筛选看全部）。
	MatchedBy         string  `json:"matched_by,omitempty"` // request_id | client_request_id
	PlatformRequestID string  `json:"platform_request_id,omitempty"`
	ClientRequestID   *string `json:"client_request_id,omitempty"`
	Tag               *string `json:"tag,omitempty"`
	ClientMatchCount  int64   `json:"client_match_count,omitempty"`
}

func (s *Service) handleBuyerLookup(w http.ResponseWriter, r *http.Request) error {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	rid := strings.TrimSpace(r.URL.Query().Get("request_id"))
	if rid == "" || len(rid) > 128 {
		return httpx.BadRequest("请填写请求 ID")
	}
	ctx := r.Context()
	out := lookupResp{RequestID: rid}
	// 1. 用量记录（不含探针）
	x, err := scanLog(s.DB.QueryRow(ctx, `SELECT `+logCols+logFrom+` WHERE (u.base_request_id = $1 OR u.litellm_call_id = $1) AND u.user_id = $2 AND u.billing_state <> 4
		ORDER BY u.request_time DESC, u.id DESC LIMIT 1`, rid, uid))
	matchedBy := "request_id"
	if db.IsNoRows(err) {
		// 平台请求 ID 没查到时，按买家自带的追踪号查最近一条
		x, err = scanLog(s.DB.QueryRow(ctx, `SELECT `+logCols+logFrom+` WHERE u.client_request_id = $1 AND u.user_id = $2 AND u.billing_state <> 4
			ORDER BY u.request_time DESC, u.id DESC LIMIT 1`, rid, uid))
		matchedBy = "client_request_id"
	}
	if err == nil {
		b := toBuyerLog(x)
		out.MatchedBy, out.PlatformRequestID, out.ClientRequestID, out.Tag = matchedBy, b.RequestID, b.ClientRequestID, b.Tag
		if matchedBy == "client_request_id" {
			if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM usage_records WHERE client_request_id = $1 AND user_id = $2 AND billing_state <> 4`,
				rid, uid).Scan(&out.ClientMatchCount); err != nil {
				return err
			}
		}
		t := b.RequestTime
		out.Found, out.Source, out.RequestTime, out.ModelCode = true, "usage", &t, b.ModelCode
		out.APIKeyID, out.APIKeyName, out.StatusCode, out.Success, out.Billing = b.APIKeyID, b.APIKeyName, b.StatusCode, b.Success, b.BillingState
		out.ListingID = b.ListingID
		if b.ErrorCode != nil {
			out.ErrorCode = *b.ErrorCode
		}
		out.Fix, out.Help = b.Fix, b.Help
		httpx.OK(w, out)
		return nil
	}
	if !db.IsNoRows(err) {
		return err
	}
	// 2. 拒绝日志
	var keyID int64
	var keyName *string
	var created time.Time
	var status int16
	var code, msg string
	var repeat int
	err = s.DB.QueryRow(ctx, `SELECT g.created_at, g.api_key_id, k.name, g.status_code, g.error_code, g.message, g.repeat_count
		FROM gateway_rejections g LEFT JOIN api_keys k ON k.id = g.api_key_id
		WHERE g.request_id = $1 AND g.user_id = $2 ORDER BY g.created_at DESC LIMIT 1`, rid, uid).
		Scan(&created, &keyID, &keyName, &status, &code, &msg, &repeat)
	if err == nil {
		kid := ids.Format(ids.APIKey, keyID)
		out.Found, out.Source, out.RequestTime, out.APIKeyID, out.APIKeyName = true, "rejection", &created, &kid, keyName
		out.StatusCode, out.ErrorCode, out.Message, out.Repeat = &status, code, msg, repeat
		out.Billing = "blocked"
		out.Fix, out.Help = httpx.FixHint(httpx.Code(code)), httpx.HelpPath(httpx.Code(code))
		httpx.OK(w, out)
		return nil
	}
	if !db.IsNoRows(err) {
		return err
	}
	out.Hint = "未找到该请求 ID。请确认 ID 正确；新请求约 15 秒后可查，鉴权失败记录保留 7 天，未携带有效 Key 的请求不予记录。"
	httpx.OK(w, out)
	return nil
}

type rejectionItem struct {
	RequestID   string    `json:"request_id"`
	RequestTime time.Time `json:"request_time"`
	APIKeyID    string    `json:"api_key_id"`
	APIKeyName  *string   `json:"api_key_name"`
	CallType    string    `json:"call_type"`
	StatusCode  int16     `json:"status_code"`
	ErrorCode   string    `json:"error_code"`
	Message     string    `json:"message"`
	Fix         string    `json:"fix"`
	Help        string    `json:"help"`
	Repeat      int       `json:"repeat_count"`
}

func (s *Service) handleBuyerRejections(w http.ResponseWriter, r *http.Request) error {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	args := []any{uid, s.now().Add(-7 * 24 * time.Hour)}
	where := `g.user_id = $1 AND g.created_at >= $2`
	if v := r.URL.Query().Get("api_key_id"); v != "" {
		kid, err := ids.Parse(ids.APIKey, v)
		if err != nil {
			return httpx.BadRequest("API Key 参数无效")
		}
		args = append(args, kid)
		where += ` AND g.api_key_id = $3`
	}
	ctx := r.Context()
	var total int64
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM gateway_rejections g WHERE `+where, args...).Scan(&total); err != nil {
		return err
	}
	rows, err := s.DB.Query(ctx, `SELECT g.request_id, g.created_at, g.api_key_id, k.name, g.call_type, g.status_code, g.error_code, g.message, g.repeat_count
		FROM gateway_rejections g LEFT JOIN api_keys k ON k.id = g.api_key_id
		WHERE `+where+` ORDER BY g.created_at DESC, g.id DESC LIMIT `+strconv.Itoa(p.PageSize)+` OFFSET `+strconv.Itoa(p.Offset()), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []rejectionItem{}
	for rows.Next() {
		var it rejectionItem
		var kid int64
		var ct int16
		if err := rows.Scan(&it.RequestID, &it.RequestTime, &kid, &it.APIKeyName, &ct, &it.StatusCode, &it.ErrorCode, &it.Message, &it.Repeat); err != nil {
			return err
		}
		it.APIKeyID = ids.Format(ids.APIKey, kid)
		it.CallType = "chat"
		if ct == enum.CallMessages {
			it.CallType = "messages"
		}
		if ct == enum.CallResponses {
			it.CallType = "responses"
		}
		if enum.IsEmbedLike(ct) {
			it.CallType = enum.CallType(ct).Code() // embeddings / rerank
		}
		it.Fix, it.Help = httpx.FixHint(httpx.Code(it.ErrorCode)), httpx.HelpPath(httpx.Code(it.ErrorCode))
		it.RequestTime = it.RequestTime.UTC()
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, p))
	return nil
}
