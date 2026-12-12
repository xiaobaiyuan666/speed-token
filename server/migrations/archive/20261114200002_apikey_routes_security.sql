-- 竞品借鉴第二批第 7、8 项（00 D40、D41，A83、A84；《竞品借鉴-词元所》第二批第 7、8 项）：Key 级自定义路由、IP 白名单、单 Key 并发上限。
--
-- （1）api_keys.ip_allowlist（0001_init 已建列 CIDR[]，第 1b 期启用，这次提前启用）：NULL = 不限；非空时调用 IP 必须落在其中一个网段内，
--      否则网关 403 ip_not_allowed。写入前由 apikey 规范化（主机位清零、IPv4 映射的 IPv6 折回 IPv4），最多 50 条，不接受 /0。
--      客户端 IP 只取边界层 Nginx 覆盖写入的 X-Real-IP（直连方须是可信反向代理，ST_TRUSTED_PROXIES），X-Forwarded-For 一律不读。
-- （2）api_keys.max_concurrency：单 Key 在途请求上限（NULL = 不单独限制）。与账号级的余额并发同时生效，取更严的那个；
--      计数用网关现有的 Redis 在途计数（gw:keyconc:{key}），不查库。
-- （3）api_keys.custom_routes：Key 级「高级：自定义路由」（NULL = 平台智能路由，默认）。JSON 数组，每个元素是一个模型的配置：
--        {"model": "统一模型名", "fallback": "smart" | "none",
--         "targets": [{"listing_id": 挂牌内部 ID, "priority": 1–10（小的先用）, "weight": 1–100}]}
--      最多 20 个模型、每个模型最多 10 个挂牌。网关鉴权那一次查询顺带读出（不新增数据库往返），挂牌状态以网关内存快照为准。
--      合并规则与回退见 docs/02 7.1「Key 级自定义路由」、server/README「Key 安全与自定义路由」。
-- 都只由 apikey 写、gateway 读。
-- （4）加锁（审查修正 A89，照 00 A80（7）的做法）：api_keys 是热表（网关每次鉴权都读，入账事务更新 quota_used）。
--      lock_timeout 5 秒拿不到 ACCESS EXCLUSIVE 就失败，不让在线流量排在 ALTER 后面等，重跑即可；
--      CHECK 一律 NOT VALID，不扫存量行（新列全是 NULL、空数组已在同一事务里改成 NULL，存量行必然满足；之后新写的行照常检查）。

SET LOCAL lock_timeout = '5s';

ALTER TABLE api_keys
  ADD COLUMN max_concurrency INTEGER,
  ADD COLUMN custom_routes   JSONB,
  ADD CONSTRAINT api_keys_max_concurrency_range CHECK (max_concurrency BETWEEN 1 AND 1000) NOT VALID,
  ADD CONSTRAINT api_keys_custom_routes_array CHECK (custom_routes IS NULL OR jsonb_typeof(custom_routes) = 'array') NOT VALID;

UPDATE api_keys SET ip_allowlist = NULL WHERE ip_allowlist IS NOT NULL AND cardinality(ip_allowlist) = 0; -- 空数组按「不限」处理
ALTER TABLE api_keys
  ADD CONSTRAINT api_keys_ip_allowlist_len CHECK (ip_allowlist IS NULL OR cardinality(ip_allowlist) BETWEEN 1 AND 50) NOT VALID;

COMMENT ON COLUMN api_keys.ip_allowlist IS 'D41 IP 白名单（NULL 不限；规范化后的 CIDR，最多 50 条）';
COMMENT ON COLUMN api_keys.max_concurrency IS 'D41 单 Key 在途请求上限（NULL 不单独限制；与账号级余额并发取更严）';
COMMENT ON COLUMN api_keys.custom_routes IS 'D40 Key 级自定义路由（NULL = 平台智能路由）：[{model, fallback, targets:[{listing_id, priority, weight}]}]';
