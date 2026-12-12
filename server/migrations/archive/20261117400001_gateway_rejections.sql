-- 平台自动化第二批「买家上手与排错」（00 D58、A240～A245；方案-自动化与体验优化 T-B5、T-B11（试调））。
--
-- （1）gateway_rejections（T-B5）：网关在鉴权阶段就拒掉、但已经认出是哪把 Key 的请求（Key 已停用、已过期、被平台拦截、账号停用、
--      IP 不在白名单、退款结算中暂停调用）。这些请求以前什么都不记，买家拿着请求 ID 在控制台查不到。
--      鉴权通过之后的拒绝（余额、限速、额度、模型范围、没有可用挂牌等）本来就写用量记录（计费状态「未计费（拦截）」），不重复写这里。
--      Key 不存在、没带 Key 的请求认不出属于谁，不记。
--      写入是异步的（不在转发路径上等库）；同一把 Key、同一个错误码每分钟只逐条写前 3 条，之后的只在最后一条上累加 repeat_count，
--      防止被拒的客户端狂刷时打爆数据库。保留 7 天（gateway.rejection_cleanup 每小时删一次过期行）。
-- （2）系统设置 key_try_hourly_limit（T-B11 立即试调）：每个买家每小时最多试调几次，默认 20。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；新表无存量数据。

SET LOCAL lock_timeout = '5s';

CREATE TABLE gateway_rejections (
  id           BIGINT PRIMARY KEY,
  request_id   TEXT NOT NULL,
  user_id      BIGINT NOT NULL,
  api_key_id   BIGINT NOT NULL,
  call_type    SMALLINT NOT NULL,
  status_code  SMALLINT NOT NULL,
  error_code   TEXT NOT NULL,
  message      TEXT NOT NULL,
  client_ip    INET,
  repeat_count INTEGER NOT NULL DEFAULT 0,
  created_at   TIMESTAMPTZ NOT NULL
);
COMMENT ON TABLE gateway_rejections IS 'D58 T-B5 网关鉴权阶段被拒、已认出 Key 的请求（拒绝日志，保留 7 天）；鉴权之后的拒绝在 usage_records（未计费·拦截）';
COMMENT ON COLUMN gateway_rejections.message IS '网关固定中文文案（不含上游或引擎文字）';
COMMENT ON COLUMN gateway_rejections.repeat_count IS '同一把 Key、同一错误码在同一分钟里逐条写满 3 条后，又被拒的次数累加在这一条上';
CREATE INDEX gateway_rejections_user_idx ON gateway_rejections (user_id, created_at DESC);
CREATE INDEX gateway_rejections_req_idx ON gateway_rejections (request_id);
CREATE INDEX gateway_rejections_created_idx ON gateway_rejections (created_at);

INSERT INTO system_settings (key, value, description) VALUES
  ('key_try_hourly_limit', '20', 'D58 T-B11 API Key「立即试调」每个买家每小时最多几次（按正常计费，一次约一分钱以内）')
ON CONFLICT (key) DO NOTHING;
