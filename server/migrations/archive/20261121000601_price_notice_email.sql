-- 涨价公示 72 小时、通知渠道：邮件与员工群机器人（00 A390；《方案-对标补齐》第 1 波第 7、8 项）。
--
-- （1）price_raise_notice_hours 默认值 24 → 72：当前值只在还等于原默认值（没人改过）时改成 72，超管已手动改过的保留；
--      已经排好的涨价不受影响（生效时刻在改价时已写进 listing_prices.effective_from）。
-- （2）email_deliveries：每条要发邮件的站内信一行（message_id 唯一，worker 的 notify.email 任务幂等），
--      只存脱敏后的收件地址与标题，不存正文；status 1 已发送 2 跳过（未绑定邮箱、已关闭邮件、渠道未配置）3 发送失败（会重试）。
-- （3）email_dev_inbox：开发假发件（ST_EMAIL_PROVIDER 为空的开发 / 测试环境）把邮件写进这张表代替真实发送，生产不写。
-- （4）staff_notify_webhook 说明更新：kind 取 wecom / dingtalk / feishu，真实发送（经 outbox 重试）；签名密钥走环境变量
--      ST_STAFF_WEBHOOK_SECRET（不进系统设置，避免在管理端明文展示）。
-- lock_timeout 5 秒；只改两行设置、建新表。

SET LOCAL lock_timeout = '5s';

UPDATE system_settings
   SET value = CASE WHEN value = COALESCE(default_value, '24'::jsonb) AND value = '24'::jsonb THEN '72'::jsonb ELSE value END,
       default_value = '72'::jsonb,
       description = '涨价生效等待（小时）。00 A390 起默认 72：公示期内近 7 天调用过该挂牌的买家收站内信（与邮件），模型详情与涨价预告页列出'
 WHERE key = 'price_raise_notice_hours';

UPDATE system_settings
   SET description = 'D54 T-O5 / 00 A390 员工通知同步推送到群机器人（kind: wecom / dingtalk / feishu；url 为空不推送；只接受各家官方机器人地址）。'
                  || '钉钉、飞书的加签密钥放环境变量 ST_STAFF_WEBHOOK_SECRET；worker 经 outbox 发送，超时 5 秒、失败退避重试'
 WHERE key = 'staff_notify_webhook';

CREATE TABLE IF NOT EXISTS email_deliveries (
  id           BIGINT PRIMARY KEY,
  message_id   BIGINT NOT NULL UNIQUE,         -- messages.id（站内信），一条站内信最多一封邮件
  user_id      BIGINT NOT NULL,
  kind         SMALLINT NOT NULL,              -- messages.kind
  to_masked    TEXT NOT NULL DEFAULT '',       -- 脱敏收件地址（a***@example.com），不存明文
  subject      TEXT NOT NULL,
  provider     TEXT NOT NULL,                  -- dev / aliyun / none
  status       SMALLINT NOT NULL CHECK (status IN (1, 2, 3)),
  skip_reason  TEXT,
  provider_ref TEXT,                           -- 渠道返回的回执号
  error        TEXT,                           -- 最近一次失败原因（已脱敏，≤ 300 字）
  attempts     INT NOT NULL DEFAULT 0,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  sent_at      TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS email_deliveries_user_idx ON email_deliveries (user_id, created_at DESC);

CREATE TABLE IF NOT EXISTS email_dev_inbox (
  id         BIGINT PRIMARY KEY,
  message_id BIGINT NOT NULL,
  to_addr    TEXT NOT NULL,
  subject    TEXT NOT NULL,
  body       TEXT NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS email_dev_inbox_to_idx ON email_dev_inbox (lower(to_addr), created_at DESC);
