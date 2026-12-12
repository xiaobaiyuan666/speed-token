-- 自动化第二批「采购、对账与会计」审查修正（00 A228）。
--
-- （1）po_availability_checks.outcome 加 7：低于目标，但本单已有时段重叠的可用率扣款单（运营按 T-O16 手工发起或之前起草的），不重复起草。
-- （2）usage_records 整组失败归因（D22：listing_attribution 不为空，失败记在 attributed_listing_ids）按时间的小索引：
--      Z33 可用率把兜底归因到平台采购挂牌的失败也算进去（与 listing_stats_5m 同一口径），这类行很少，部分索引很小。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；新约束 NOT VALID。

SET LOCAL lock_timeout = '5s';

ALTER TABLE po_availability_checks DROP CONSTRAINT IF EXISTS po_availability_checks_outcome_check;
ALTER TABLE po_availability_checks ADD CONSTRAINT po_availability_checks_outcome_check CHECK (outcome BETWEEN 1 AND 7) NOT VALID;
COMMENT ON COLUMN po_availability_checks.outcome IS '1 达标 2 已起草扣款 3 样本不足 4 没有平台采购挂牌 5 时段内没有采购成本 6 开关关着只记结果 7 已有同期可用率扣款单不重复起草（A228）';

CREATE INDEX IF NOT EXISTS usage_records_group_attr_idx ON usage_records (request_time) WHERE listing_attribution IS NOT NULL;
