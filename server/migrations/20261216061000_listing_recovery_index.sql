SET LOCAL lock_timeout = '5s';

-- 恢复跟踪按挂牌查询已解除的拦截，现有的活动拦截索引只覆盖 lifted_at 为空的行。
CREATE INDEX gateway_blocklist_recovered_idx ON gateway_blocklist(scope_id, lifted_at DESC, id DESC)
    WHERE scope = 1 AND lifted_at IS NOT NULL;
