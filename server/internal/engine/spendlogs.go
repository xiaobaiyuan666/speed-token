package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SpendLogs 直连 LiteLLM 库只读查询 LiteLLM_SpendLogs。
//
// 注意：上游每次返回相同响应 ID 时 SpendLogs 会静默丢行，所以它不是计量权威，只作交叉核对；
// 计量权威是网关自己读到的 usage。查询只选白名单列，永远不读 messages、response、proxy_server_request（正文不落盘）。
type SpendLogs struct {
	pool *pgxpool.Pool
}

// OpenSpendLogs 连接 LiteLLM 库。会话强制只读（default_transaction_read_only=on）；生产应另配只读账号（7.3）。
func OpenSpendLogs(ctx context.Context, dsn string) (*SpendLogs, error) {
	if dsn == "" {
		return nil, errors.New("engine: ST_ENGINE_SPENDLOG_DSN 为空")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("engine: 解析 SpendLogs 连接串: %w", err)
	}
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = map[string]string{}
	}
	cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	cfg.ConnConfig.RuntimeParams["application_name"] = "speedtoken-spendlogs"
	cfg.ConnConfig.RuntimeParams["timezone"] = "UTC"
	cfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.Ping(pctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("engine: 连接 LiteLLM 库失败: %w", err)
	}
	return &SpendLogs{pool: pool}, nil
}

// Close 关闭连接池。
func (s *SpendLogs) Close() { s.pool.Close() }

// SpendLog 是一行 SpendLogs 的白名单字段。
type SpendLog struct {
	RequestID           string  // 主键，取上游响应 ID（V12 的丢行原因）
	CallID              string  // litellm_call_id = 网关注入的请求 ID
	CallType            string  // acompletion / anthropic_messages 等
	Status              string  // success / failure
	APIKeyHash          string  // api_key 列（引擎侧哈希）
	User                string  // 引擎 user_id = usr_xxx
	ModelID             string  // model_info.id = lst_xxx
	ModelGroup          string  // 统一模型名
	Spend               float64 // 引擎算的成本（元），只比对
	PromptTokens        int64   // 注意：chat 路径含缓存，messages 路径口径待确认
	CompletionTokens    int64
	TotalTokens         int64
	StartTime           time.Time       // UTC
	EndTime             time.Time       // UTC
	CompletionStartTime *time.Time      // 首字时间
	UsageObject         json.RawMessage // metadata->'usage_object'，含缓存明细
}

const spendCols = `request_id, COALESCE(litellm_call_id, ''), COALESCE(call_type, ''), COALESCE(status, ''),
	COALESCE(api_key, ''), COALESCE("user", ''), COALESCE(model_id, ''), COALESCE(model_group, ''),
	COALESCE(spend, 0), COALESCE(prompt_tokens, 0), COALESCE(completion_tokens, 0), COALESCE(total_tokens, 0),
	"startTime", "endTime", "completionStartTime", metadata->'usage_object'`

func scanSpend(row pgx.CollectableRow) (SpendLog, error) {
	var l SpendLog
	var st, et time.Time
	var cst *time.Time
	var usage []byte
	err := row.Scan(&l.RequestID, &l.CallID, &l.CallType, &l.Status, &l.APIKeyHash, &l.User, &l.ModelID, &l.ModelGroup,
		&l.Spend, &l.PromptTokens, &l.CompletionTokens, &l.TotalTokens, &st, &et, &cst, &usage)
	// 列类型是 timestamp without time zone，引擎写入的是 UTC
	l.StartTime = time.Date(st.Year(), st.Month(), st.Day(), st.Hour(), st.Minute(), st.Second(), st.Nanosecond(), time.UTC)
	l.EndTime = time.Date(et.Year(), et.Month(), et.Day(), et.Hour(), et.Minute(), et.Second(), et.Nanosecond(), time.UTC)
	if cst != nil {
		t := time.Date(cst.Year(), cst.Month(), cst.Day(), cst.Hour(), cst.Minute(), cst.Second(), cst.Nanosecond(), time.UTC)
		l.CompletionStartTime = &t
	}
	if len(usage) > 0 && string(usage) != "null" {
		l.UsageObject = usage
	}
	return l, err
}

// ByCallIDs 按 litellm_call_id 批量查询（入账对账时按网关请求 ID 匹配）。
func (s *SpendLogs) ByCallIDs(ctx context.Context, callIDs []string) ([]SpendLog, error) {
	if len(callIDs) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT `+spendCols+` FROM "LiteLLM_SpendLogs" WHERE litellm_call_id = ANY($1)`, callIDs)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanSpend)
}

// Cursor 是按 ("startTime", request_id) 的翻页游标。
type Cursor struct {
	StartTime time.Time
	RequestID string
}

// Range 按开始时间扫描 [from, to) 窗口，按 ("startTime", request_id) 升序翻页；after 为零值时从窗口起点开始。
// 增量对账与日对账用它。
func (s *SpendLogs) Range(ctx context.Context, from, to time.Time, after Cursor, limit int) ([]SpendLog, error) {
	if limit <= 0 || limit > 5000 {
		limit = 1000
	}
	if after.StartTime.IsZero() {
		after.StartTime = from
	}
	rows, err := s.pool.Query(ctx, `SELECT `+spendCols+` FROM "LiteLLM_SpendLogs"
		WHERE "startTime" >= $1 AND "startTime" < $2 AND ("startTime", request_id) > ($3, $4)
		ORDER BY "startTime", request_id LIMIT $5`,
		from.UTC(), to.UTC(), after.StartTime.UTC(), after.RequestID, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanSpend)
}

// Watermark 返回 SpendLogs 当前最大的 startTime（对账水位，管理端引擎状态页展示）。
func (s *SpendLogs) Watermark(ctx context.Context) (time.Time, error) {
	var t *time.Time
	if err := s.pool.QueryRow(ctx, `SELECT max("startTime") FROM "LiteLLM_SpendLogs"`).Scan(&t); err != nil {
		return time.Time{}, err
	}
	if t == nil {
		return time.Time{}, nil
	}
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC), nil
}
