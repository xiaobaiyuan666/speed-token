-- 挂牌能力声明与核实（00 A391，《方案-对标补齐》第 2 波「挂牌能力声明与按能力路由」）。
-- 由协调人先建，供两组共用：卖家声明 + 验真核实（R2 组）、网关按能力路由（R1 组）。
--
-- cap_tools / cap_vision / cap_json 取值：
--   0 未声明（未核实）
--   1 已声明、待核实
--   2 已核实支持（验真实测通过；未声明但实测支持也记 2）
--   3 已核实不支持（声明了但实测不通过，或实测明确不支持）
-- 网关口径：请求用到某能力时，3 的挂牌一律不选；有 2 的挂牌时只在 2 里选；都没有 2 时退回 0、1（存量挂牌未复测时不至于全部不可用）。
-- declared_* 是卖家承诺值（可空），可信报告用来与实测对比。

ALTER TABLE listings
  ADD COLUMN IF NOT EXISTS cap_tools  SMALLINT NOT NULL DEFAULT 0 CHECK (cap_tools  BETWEEN 0 AND 3),
  ADD COLUMN IF NOT EXISTS cap_vision SMALLINT NOT NULL DEFAULT 0 CHECK (cap_vision BETWEEN 0 AND 3),
  ADD COLUMN IF NOT EXISTS cap_json   SMALLINT NOT NULL DEFAULT 0 CHECK (cap_json   BETWEEN 0 AND 3),
  ADD COLUMN IF NOT EXISTS declared_context_len    INT,
  ADD COLUMN IF NOT EXISTS declared_max_output     INT,
  ADD COLUMN IF NOT EXISTS declared_ttft_p50_ms    INT,
  ADD COLUMN IF NOT EXISTS caps_verified_at        TIMESTAMPTZ;

COMMENT ON COLUMN listings.cap_tools  IS '工具调用能力：0 未声明 1 声明待核实 2 核实支持 3 核实不支持（00 A391）';
COMMENT ON COLUMN listings.cap_vision IS '图片输入能力：取值同 cap_tools（00 A391）';
COMMENT ON COLUMN listings.cap_json   IS 'JSON 模式（response_format）能力：取值同 cap_tools（00 A391）';
