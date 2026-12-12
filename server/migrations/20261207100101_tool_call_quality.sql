-- 00 D108（2026-12-07）：工具调用正确率。
--   编程代理（Claude Code、Codex）最怕上游返回的工具调用格式出错（工具名不在声明里、参数不是合法 JSON）。网关在转发响应时顺带校验，
--   每次请求记：是否带工具、响应里的工具调用数、其中不合格数（internal/gateway/toolcheck.go）；被长度上限截断的响应两个数都记 0。
--   market.aggregate 把近 7 天的结果按挂牌汇总到 listing_metrics（7 天窗口那一行），报价表展示、带工具的请求路由时把正确率明显偏低的挂牌排到最后。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；加带常量默认值的列不重写表（分区表的子分区一并加）。
SET LOCAL lock_timeout = '5s';

ALTER TABLE request_meters ADD COLUMN IF NOT EXISTS has_tools BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE request_meters ADD COLUMN IF NOT EXISTS tool_calls_n SMALLINT NOT NULL DEFAULT 0;
ALTER TABLE request_meters ADD COLUMN IF NOT EXISTS tool_calls_bad SMALLINT NOT NULL DEFAULT 0;
COMMENT ON COLUMN request_meters.has_tools IS '00 D108 请求是否带了工具（tools / functions 非空）';
COMMENT ON COLUMN request_meters.tool_calls_n IS '00 D108 响应里的工具调用数（被截断的响应记 0）';
COMMENT ON COLUMN request_meters.tool_calls_bad IS '00 D108 其中格式不合格的工具调用数（工具名不在请求声明里，或参数不是合法 JSON 对象）';

ALTER TABLE listing_metrics ADD COLUMN IF NOT EXISTS tool_calls_n INTEGER NOT NULL DEFAULT 0;
ALTER TABLE listing_metrics ADD COLUMN IF NOT EXISTS tool_calls_bad INTEGER NOT NULL DEFAULT 0;
COMMENT ON COLUMN listing_metrics.tool_calls_n IS '00 D108 窗口内买家请求返回的工具调用数（只在 7 天窗口那一行写；成功、没被截断、客户端没断开的请求）';
COMMENT ON COLUMN listing_metrics.tool_calls_bad IS '00 D108 其中格式不合格数；正确率 = 1 − bad ÷ n';

INSERT INTO system_settings (key, value, description, default_value) VALUES
  ('tool_ok_min_calls', '50', '00 D108：近 7 天工具调用数达到它，才展示工具调用正确率、才参与带工具请求的路由降位', '50'),
  ('tool_ok_demote_ppm', '970000', '00 D108：工具调用正确率低于该值（97%）且样本够的挂牌，带工具的请求把它排到最后（其余挂牌都失败才用）', '970000'),
  ('tool_ok_stable_ppm', '995000', '00 D108：工具调用正确率不低于该值（99.5%）且样本够的挂牌，报价表可按「工具调用稳定」筛选', '995000')
ON CONFLICT (key) DO NOTHING;
