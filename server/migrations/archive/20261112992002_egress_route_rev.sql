-- 卖家自配代理（功能 B，D17）审查修正：反代路由按版本号精确命中、正式路由切换有过渡期、代理失败按槽位与版本号统计。可重复执行。
--
-- 1. egress_retired_routes：正式代理（kind 5）或配了代理的资产正式地址（kind 4）生效时，把切换前的 f 路由
--    （版本号 = 旧 proxy_rev、旧 origin、旧密文）留一段过渡期。LiteLLM 多进程切到新 api_base 之前，
--    还在用旧地址 /x/<资产>/f<旧版本号> 的正式流量继续走旧代理 / 旧 origin，不会 404 或变成「新路径 + 旧主机」。
--    过渡期：至少到 expires_at；挂牌引擎同步没追上（engine_synced_version < version）时顺延，最长到 retired_at + 1 小时。
-- 2. egress_denied_logs 加 route_slot（enum.RouteSlot：1 f 正式 2 p 待生效）与 route_rev（f 为 proxy_rev，p 为 pending_version_id）：
--    资产详情「近 24 小时代理失败」只统计当前代理那个槽位与版本号的记录，放弃的新代理、换下来的旧代理的失败不再算到当前代理名下。

CREATE TABLE IF NOT EXISTS egress_retired_routes (
  asset_id   BIGINT NOT NULL REFERENCES assets(id),
  rev        BIGINT NOT NULL,              -- 切换前的 proxy_rev（反代路径槽位段 f<rev>）
  base_url   TEXT NOT NULL,                -- 切换前的正式地址（origin 与 base_path 由它与 host、port 拼出）
  base_host  TEXT NOT NULL,
  base_port  INT NOT NULL,
  sealed     BYTEA NOT NULL,               -- 切换前的代理密文（egress 公钥封装，平台其他组件解不开）
  retired_at TIMESTAMPTZ NOT NULL,
  expires_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (asset_id, rev)
);
COMMENT ON TABLE egress_retired_routes IS 'D17：正式反代路由切换后的过渡期路由（旧 f 版本），过期后由 ApplyPendingChange 顺手清理';

ALTER TABLE egress_denied_logs
  ADD COLUMN IF NOT EXISTS route_slot SMALLINT CHECK (route_slot IN (1, 2)), -- 1 f 正式 2 p 待生效；CONNECT 模式为 NULL
  ADD COLUMN IF NOT EXISTS route_rev  BIGINT;                                -- f：proxy_rev；p：pending_version_id；路径没带版本号时为 NULL

CREATE INDEX IF NOT EXISTS egress_denied_logs_asset_slot_idx ON egress_denied_logs (asset_id, route_slot, route_rev, created_at DESC)
  WHERE asset_id IS NOT NULL;
