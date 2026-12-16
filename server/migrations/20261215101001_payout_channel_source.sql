-- 记录核验发生时的渠道类型。旧数据没有可靠来源，保留 NULL，不按当前运行环境推断。
SET LOCAL lock_timeout = '5s';

ALTER TABLE payout_accounts ADD COLUMN IF NOT EXISTS channel_source TEXT
    CHECK (channel_source IN ('fake', 'unconfigured', 'provider'));
COMMENT ON COLUMN payout_accounts.channel_source IS '账户核验来源：fake 模拟、unconfigured 未接入、provider 外部渠道。空值为尚未核验或旧记录未注明';
