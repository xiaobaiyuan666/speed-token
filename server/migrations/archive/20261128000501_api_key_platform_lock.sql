-- 平台停用 Key（00 D74 第 12 条、02 硬规则 9）：内容安全复核「确认违规 + 停用该 Key」与重复命中自动停用，买家不能自己在控制台重新启用，
-- 要经「联系平台」人工复核、由运营在内容安全页解除。风控事件「停用该 Key」（D63）不加锁，买家仍可自己重新启用（A340）。
-- platform_lock_reason 只写记录号与规则（例如「内容安全复核确认违规（命中记录 csh_…）」），不写命中内容（1a-26）。

SET LOCAL lock_timeout = '5s';

ALTER TABLE api_keys
    ADD COLUMN IF NOT EXISTS platform_locked_at   timestamptz,
    ADD COLUMN IF NOT EXISTS platform_lock_reason text;
