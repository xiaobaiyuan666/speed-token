-- 卖家自配出站代理（功能 B，00 D17；design-overhead-proxy FINAL-SPEC「B」业务侧第 1 条）：资产的代理配置列、待生效列、
-- 平台出口线路预留列；pending_kind 放宽到 (3,4,5)（5 = enum.ReviewProxyChange，code proxy_change）。
-- 凭证不进明文列：proxy_sealed 是用 egress 公钥封装（platform/sealbox，AAD = proxyaddr.SealAAD(ast_…)）的 JSON
-- {scheme, host, port, user, pass}，只有 egress 能解；明文 scheme/host/port 只用于展示与复查。可重复执行。

ALTER TABLE assets
  ADD COLUMN IF NOT EXISTS proxy_scheme   SMALLINT CHECK (proxy_scheme IN (1, 2, 3)),  -- 1 http 2 https 3 socks5（enum.ProxyHTTP/HTTPS/SOCKS5）；NULL = 不配代理
  ADD COLUMN IF NOT EXISTS proxy_host     TEXT,                                         -- 小写域名或 IP 字面量（不含凭证）
  ADD COLUMN IF NOT EXISTS proxy_port     INT CHECK (proxy_port BETWEEN 1 AND 65535),
  ADD COLUMN IF NOT EXISTS proxy_user_set BOOLEAN NOT NULL DEFAULT false,               -- 是否配了账号（界面只显示「已配置账号」）
  ADD COLUMN IF NOT EXISTS proxy_sealed   BYTEA,                                        -- sealbox 密文
  ADD COLUMN IF NOT EXISTS proxy_rev      INT NOT NULL DEFAULT 0,                       -- 每次修改递增的不透明版本号（egress 按它重建连接池）
  ADD COLUMN IF NOT EXISTS pending_proxy_scheme   SMALLINT CHECK (pending_proxy_scheme IN (1, 2, 3)),
  ADD COLUMN IF NOT EXISTS pending_proxy_host     TEXT,
  ADD COLUMN IF NOT EXISTS pending_proxy_port     INT CHECK (pending_proxy_port BETWEEN 1 AND 65535),
  ADD COLUMN IF NOT EXISTS pending_proxy_user_set BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN IF NOT EXISTS pending_proxy_sealed   BYTEA,
  ADD COLUMN IF NOT EXISTS pending_proxy_clear    BOOLEAN NOT NULL DEFAULT false,       -- 待生效变更是「去掉代理」
  ADD COLUMN IF NOT EXISTS egress_line    TEXT;                                         -- 预留：平台出口线路（香港 / 美国），一期恒为 NULL

DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = 'assets'::regclass AND conname = 'assets_egress_line_chk') THEN
    ALTER TABLE assets ADD CONSTRAINT assets_egress_line_chk CHECK (egress_line IS NULL);
  END IF;
  -- 正式列：类型、主机、端口、密文同空同有；没有代理时不能标记配了账号
  IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = 'assets'::regclass AND conname = 'assets_proxy_chk') THEN
    ALTER TABLE assets ADD CONSTRAINT assets_proxy_chk CHECK (
      (proxy_scheme IS NULL) = (proxy_host IS NULL) AND (proxy_host IS NULL) = (proxy_port IS NULL)
      AND (proxy_port IS NULL) = (proxy_sealed IS NULL) AND (proxy_sealed IS NOT NULL OR NOT proxy_user_set));
  END IF;
  -- 待生效列：同上；「去掉代理」时待生效代理列全空；有任何代理变更必须挂在 pending_kind = 5 上，反之亦然
  IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = 'assets'::regclass AND conname = 'assets_pending_proxy_chk') THEN
    ALTER TABLE assets ADD CONSTRAINT assets_pending_proxy_chk CHECK (
      (pending_proxy_scheme IS NULL) = (pending_proxy_host IS NULL) AND (pending_proxy_host IS NULL) = (pending_proxy_port IS NULL)
      AND (pending_proxy_port IS NULL) = (pending_proxy_sealed IS NULL) AND (pending_proxy_sealed IS NOT NULL OR NOT pending_proxy_user_set)
      AND NOT (pending_proxy_clear AND pending_proxy_sealed IS NOT NULL)
      AND COALESCE(pending_kind = 5, false) = (pending_proxy_sealed IS NOT NULL OR pending_proxy_clear));
  END IF;
END $$;

-- 放宽 pending_kind：原列级 CHECK (pending_kind IN (3, 4)) 的约束名由 PG 生成，按定义查出来删掉，再加具名约束
DO $$
DECLARE c text;
BEGIN
  FOR c IN SELECT conname FROM pg_constraint
            WHERE conrelid = 'assets'::regclass AND contype = 'c' AND conname <> 'assets_pending_kind_chk'
              AND pg_get_constraintdef(oid) ~ 'pending_kind = ANY|pending_kind IN'
              AND pg_get_constraintdef(oid) !~ 'pending_proxy'
  LOOP
    EXECUTE format('ALTER TABLE assets DROP CONSTRAINT %I', c);
  END LOOP;
  IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = 'assets'::regclass AND conname = 'assets_pending_kind_chk') THEN
    ALTER TABLE assets ADD CONSTRAINT assets_pending_kind_chk CHECK (pending_kind IN (3, 4, 5)); -- 3 换 Key 4 换地址 5 换代理
  END IF;
END $$;

COMMENT ON COLUMN assets.proxy_scheme IS '卖家出站代理类型 1 http 2 https 3 socks5；NULL 直连平台出口（D17）';
COMMENT ON COLUMN assets.proxy_sealed IS 'egress 公钥封装的代理配置（platform/sealbox），只有 egress 能解';
COMMENT ON COLUMN assets.egress_line IS '预留：平台出口线路，一期恒为 NULL（D17）';

-- egress 反代路由表（GET /internal/egress/routes）按「配了代理」筛资产
CREATE INDEX IF NOT EXISTS assets_proxy_route_idx ON assets (id)
  WHERE deleted_at IS NULL AND (proxy_sealed IS NOT NULL OR pending_kind IS NOT NULL);

-- 资产详情「近 24 小时代理失败次数与最近原因」：egress 的拒绝 / 失败记录按路由里的资产写 asset_id
CREATE INDEX IF NOT EXISTS egress_denied_logs_asset_idx ON egress_denied_logs (asset_id, created_at DESC) WHERE asset_id IS NOT NULL;
