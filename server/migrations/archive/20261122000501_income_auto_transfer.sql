-- 余额不足时自动转入卖出收入（00 A391；《方案-对标补齐》第 2 档第 2 行，1b 规划）。
--
-- 卖家兼买家在「收入与结算 › 转入记录」开启：充值余额（cash_refundable + cash_transferred，不含赠送）低于阈值时，
-- 把已可用的卖出收入按「随时转」规则（02 10.7：前置校验、关联方暂挂、集中度复核、单笔下限、平台单日上限）转入余额，
-- 记 cash_transferred（不可退）。每次最多「每次转入金额」，本人另设「每天自动转入上限」（北京时间自然日），
-- 与平台 income_transfer_daily_max 取小（自动转入也占随时转的当日额度）。
--
-- （1）income_auto_transfer_rules：每人一行，默认关闭；last_* 记最近一次触发的结果（页面展示，不另发「没转成」的站内信）。
-- （2）income_transfers.auto：系统按规则发起的随时转为 true（转入记录显示「自动转入」；本人每日自动上限按它汇总）。
--      幂等键 auto:<wallets.version>：同一个余额状态最多触发一笔（worker 每分钟扫，多实例或重跑都只成一笔）。
-- （3）系统设置 income_auto_transfer_enabled：平台总开关，默认 false（关着时任务不跑、页面不能开启）。

SET LOCAL lock_timeout = '5s';

INSERT INTO system_settings (key, value, description) VALUES
  ('income_auto_transfer_enabled', 'false', '00 A391 余额不足时自动转入卖出收入：平台总开关（默认关闭）。打开后卖家可在「收入与结算 › 转入记录」设置阈值、每次金额、每天上限')
ON CONFLICT (key) DO NOTHING;

CREATE TABLE income_auto_transfer_rules (
  user_id         BIGINT PRIMARY KEY REFERENCES users(id),
  enabled         BOOLEAN NOT NULL DEFAULT false,
  threshold       BIGINT NOT NULL CHECK (threshold > 0 AND threshold % 10000 = 0),  -- 充值余额低于它时触发（微元，到分）
  amount          BIGINT NOT NULL CHECK (amount > 0 AND amount % 10000 = 0),        -- 每次最多转入（微元，到分）
  daily_max       BIGINT NOT NULL CHECK (daily_max >= amount AND daily_max % 10000 = 0), -- 本人每天自动转入上限（微元）
  last_version    BIGINT,                 -- 最近一次触发时的 wallets.version
  last_run_at     TIMESTAMPTZ,
  last_result     SMALLINT CHECK (last_result IN (1, 2, 3, 4)), -- 1 已转入 2 转人工复核 3 跳过（无可转、到上限） 4 不能转（前置校验）
  last_message    TEXT,
  last_transfer_id BIGINT,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX income_auto_transfer_rules_enabled_idx ON income_auto_transfer_rules (user_id) WHERE enabled;

ALTER TABLE income_transfers ADD COLUMN auto BOOLEAN NOT NULL DEFAULT false;
CREATE INDEX income_transfers_auto_idx ON income_transfers (user_id, created_at) WHERE auto;
