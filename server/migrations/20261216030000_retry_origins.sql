SET LOCAL lock_timeout = '5s';

-- 大多数用量没有第二次尝试。按首轮挂牌查异常时，只索引有重试快照的少数记录。
-- 与 billing.RetriedSQL 共享第二次尝试的判断，不能凭单条路由快照推断重试。
CREATE INDEX usage_records_retry_origin_idx
    ON usage_records ((attempts->0->>'listing_short_code'), request_time)
    WHERE jsonb_typeof(attempts->1) = 'object';
