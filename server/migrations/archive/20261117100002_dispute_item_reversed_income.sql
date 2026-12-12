-- 自动化第二批审查修复（00 A189）：dispute_items 记这一笔争议自己冲掉的卖家收入。
-- 平台赔付卖家（自动退款被复核推翻）按本争议冲掉的卖家收入赔，不能把同一请求在之前别的争议里被退的部分也算进去。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；常量默认值，PostgreSQL 11 起加列不重写表。
SET LOCAL lock_timeout = '5s';

ALTER TABLE dispute_items ADD COLUMN reversed_income BIGINT NOT NULL DEFAULT 0;
COMMENT ON COLUMN dispute_items.reversed_income IS 'A189 这笔争议的冲正冲掉的卖家收入合计（正数）；平台赔付卖家按它求和';
