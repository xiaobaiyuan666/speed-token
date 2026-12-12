-- 00 D109（2026-12-07）：结构化输出正确率与缓存命中率（对标 OpenRouter 的 structured output error rate / cache hit rate）。
--   结构化输出：请求要求 JSON 输出（chat 的 response_format、Responses 的 text.format 为 json_object / json_schema）时，网关在转发响应时
--   顺带校验正文是不是合法的 JSON 对象（internal/gateway/toolcheck.go 的 jsonCheck）。每次请求记 json_out：0 = 不适用或不计入
--   （没要求 JSON、被截断、拒答、只返回工具调用、正文超过校验上限），1 = 合格，2 = 不合格。
--   缓存命中率：近 7 天成功请求里，上游上报的缓存读取 token ÷ 输入 token 总量（普通输入 + 缓存读取 + 缓存写入）。
--   market.aggregate 把两项按挂牌汇总到 listing_metrics（7 天窗口那一行），报价表与可信报告展示；不参与路由。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；加带常量默认值的列不重写表（分区表的子分区一并加）。
SET LOCAL lock_timeout = '5s';

ALTER TABLE request_meters ADD COLUMN IF NOT EXISTS json_out SMALLINT NOT NULL DEFAULT 0;
COMMENT ON COLUMN request_meters.json_out IS '00 D109 结构化输出校验：0 不适用或不计入，1 正文是合法 JSON 对象，2 不是';

ALTER TABLE listing_metrics ADD COLUMN IF NOT EXISTS json_n INTEGER NOT NULL DEFAULT 0;
ALTER TABLE listing_metrics ADD COLUMN IF NOT EXISTS json_bad INTEGER NOT NULL DEFAULT 0;
ALTER TABLE listing_metrics ADD COLUMN IF NOT EXISTS cache_read_tokens BIGINT NOT NULL DEFAULT 0;
ALTER TABLE listing_metrics ADD COLUMN IF NOT EXISTS cache_input_tokens BIGINT NOT NULL DEFAULT 0;
ALTER TABLE listing_metrics ADD COLUMN IF NOT EXISTS cache_req_n INTEGER NOT NULL DEFAULT 0;
COMMENT ON COLUMN listing_metrics.json_n IS '00 D109 窗口内计入校验的结构化输出请求数（只在 7 天窗口那一行写）';
COMMENT ON COLUMN listing_metrics.json_bad IS '00 D109 其中正文不是合法 JSON 对象的请求数；正确率 = 1 − bad ÷ n';
COMMENT ON COLUMN listing_metrics.cache_read_tokens IS '00 D109 窗口内成功请求上游上报的缓存读取 token（只在 7 天窗口那一行写）';
COMMENT ON COLUMN listing_metrics.cache_input_tokens IS '00 D109 同一批请求的输入 token 总量（普通输入 + 缓存读取 + 缓存写入）；命中率 = cache_read_tokens ÷ 它';
COMMENT ON COLUMN listing_metrics.cache_req_n IS '00 D109 同一批请求的请求数（上游报了用量的成功请求）';
