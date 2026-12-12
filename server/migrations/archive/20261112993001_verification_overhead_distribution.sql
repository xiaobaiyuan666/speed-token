-- 附加量分布与缓存折算（00 D18、D19、A53、A54；2026-11-12 真实中转站实测后定）。
--
-- D18：同一上游的附加量会按请求内容在几档之间跳（gpt-6-astra 实测约 4100 / 18300 / 22860），V17 改为多条不同内容的短提示词测分布。
--   overhead_in_tokens / overhead_last_tokens / overhead_baseline_tokens 的口径从「最短请求中位数」改为「分布上限 max」：
--   计费扣减上限、计量交叉校验、余额预检、可用上下文与「明显变大」判定都用 max（买家不吃亏）；
--   新增 min / 中位数：展示区间「每次附加约 min～max token」，比价 / 路由的每次固定成本用中位数。
-- D19：「每次约 ¥x」按附加部分的缓存命中比例折算。
--
-- 回填：已有实测值的挂牌 min = 中位数 = 现有值（旧口径只有一个值，视为固定附加量）；缓存命中比例 NULL（按 0，即按全价，偏保守），
-- 下一次验真或探活汇总后更新。所有新列可空，读取方把 NULL 当「未知」处理。

ALTER TABLE listings
  ADD COLUMN IF NOT EXISTS overhead_min_tokens         BIGINT CHECK (overhead_min_tokens >= 0),
  ADD COLUMN IF NOT EXISTS overhead_median_tokens      BIGINT CHECK (overhead_median_tokens >= 0),
  ADD COLUMN IF NOT EXISTS overhead_last_min_tokens    BIGINT CHECK (overhead_last_min_tokens >= 0),
  ADD COLUMN IF NOT EXISTS overhead_last_median_tokens BIGINT CHECK (overhead_last_median_tokens >= 0),
  ADD COLUMN IF NOT EXISTS overhead_cache_ppm          INT CHECK (overhead_cache_ppm BETWEEN 0 AND 1000000),
  ADD COLUMN IF NOT EXISTS overhead_cache_verify_ppm   INT CHECK (overhead_cache_verify_ppm BETWEEN 0 AND 1000000),
  ADD COLUMN IF NOT EXISTS overhead_cache_source       SMALLINT CHECK (overhead_cache_source IN (1, 2)),
  ADD COLUMN IF NOT EXISTS overhead_cache_updated_at   TIMESTAMPTZ;

COMMENT ON COLUMN listings.overhead_in_tokens IS '生效附加量上限（D18 起为 V17 分布的 max）：计费扣减上限、计量交叉校验、余额预检、可用上下文用它；NULL = 未实测，按 0';
COMMENT ON COLUMN listings.overhead_baseline_tokens IS '附加量复测基线（max 口径）：首次实测或运营认可时确认；「明显变大」= 最近实测 max 与它比';
COMMENT ON COLUMN listings.overhead_last_tokens IS '最近一次实测的 max（明显变大暂停时不进生效值）';
COMMENT ON COLUMN listings.overhead_min_tokens IS '生效附加量分布的最小值（D18）：展示区间下限；探活汇总可下调';
COMMENT ON COLUMN listings.overhead_median_tokens IS '生效附加量分布的中位数（D18）：比价 / 路由每次固定成本、「每次约 ¥x」用它；探活汇总持续更新，不超过 max';
COMMENT ON COLUMN listings.overhead_last_min_tokens IS '最近一次实测的 min（与 overhead_last_tokens 同时写，运营认可时搬进生效值）';
COMMENT ON COLUMN listings.overhead_last_median_tokens IS '最近一次实测的中位数';
COMMENT ON COLUMN listings.overhead_cache_ppm IS '附加部分的缓存命中比例（D19，ppm）：生效值，「每次约 ¥x」与比价用；buyer 挂牌买家流量样本够时取流量中位数，否则取验真值；NULL = 未知按 0';
COMMENT ON COLUMN listings.overhead_cache_verify_ppm IS '最近一次验真（V17）测出的附加部分缓存命中比例（ppm）';
COMMENT ON COLUMN listings.overhead_cache_source IS 'overhead_cache_ppm 的来源：1 验真 2 买家实际流量（最近 overhead_cache_window_days 天中位数）';

UPDATE listings SET overhead_min_tokens = overhead_in_tokens, overhead_median_tokens = overhead_in_tokens
 WHERE overhead_in_tokens IS NOT NULL AND overhead_median_tokens IS NULL;
UPDATE listings SET overhead_last_min_tokens = overhead_last_tokens, overhead_last_median_tokens = overhead_last_tokens
 WHERE overhead_last_tokens IS NOT NULL AND overhead_last_median_tokens IS NULL;

ALTER TABLE verification_reports
  ADD COLUMN IF NOT EXISTS overhead_min_tokens    BIGINT CHECK (overhead_min_tokens >= 0),
  ADD COLUMN IF NOT EXISTS overhead_median_tokens BIGINT CHECK (overhead_median_tokens >= 0),
  ADD COLUMN IF NOT EXISTS overhead_cache_ppm     INT CHECK (overhead_cache_ppm BETWEEN 0 AND 1000000),
  ADD COLUMN IF NOT EXISTS overhead_prompt_tokens BIGINT[];
COMMENT ON COLUMN verification_reports.overhead_tokens IS 'V17 实测附加量上限 max（D18；max 低于 overhead_min_tokens 时整组按 0）；NULL = 本次没测或没有样本';
COMMENT ON COLUMN verification_reports.overhead_min_tokens IS 'V17 实测附加量最小值';
COMMENT ON COLUMN verification_reports.overhead_median_tokens IS 'V17 实测附加量中位数（每条提示词先取自己的中位数，再在提示词之间取中位数，避免最短请求样本多而压过其他内容）';
COMMENT ON COLUMN verification_reports.overhead_cache_ppm IS 'V17 样本里附加部分的缓存命中比例中位数（ppm，min(上游缓存读, 附加量) ÷ 附加量）；没有缓存读上报为 0';
COMMENT ON COLUMN verification_reports.overhead_prompt_tokens IS 'V17 每条提示词的附加量（各自中位数），探活汇总时与探活观测合并更新生效中位数 / 最小值';

-- 探活与 V17 的原始观测（未封顶）：上游输入总量 − 平台计数。扣减量 overhead_tokens 被生效上限封顶，看不出变大，所以另存。
ALTER TABLE verification_probe_calls ADD COLUMN IF NOT EXISTS overhead_observed BIGINT;
COMMENT ON COLUMN verification_probe_calls.overhead_observed IS 'V17 与探活的附加量原始观测（上游输入总量 − 平台计数，不封顶，可为负）；其他检测项为 NULL';
CREATE INDEX IF NOT EXISTS verification_probe_calls_overhead_obs_idx ON verification_probe_calls (listing_id, created_at DESC)
  WHERE overhead_observed IS NOT NULL;

-- 附加量与缓存命中的滚动监控（verification.overhead_stats 每小时汇总；只作监控与生效值更新，不改判）。
CREATE TABLE IF NOT EXISTS listing_overhead_stats (
  listing_id          BIGINT PRIMARY KEY REFERENCES listings(id),
  window_days         INT NOT NULL,
  live_n              INT NOT NULL DEFAULT 0,     -- 窗口内探活观测次数
  live_min            BIGINT,
  live_median         BIGINT,
  live_max            BIGINT,
  live_cache_ppm      INT,                        -- 探活样本附加部分缓存命中比例中位数
  traffic_n           INT NOT NULL DEFAULT 0,     -- 窗口内买家实际流量里 adj > 0 的笔数
  traffic_adj_median  BIGINT,                     -- 买家流量 adj 分布（监控，不改判；seller 挂牌的 adj 被上限封顶）
  traffic_adj_p90     BIGINT,
  traffic_adj_max     BIGINT,
  traffic_cache_n     INT NOT NULL DEFAULT 0,     -- buyer 挂牌带上游缓存读上报的笔数
  traffic_cache_ppm   INT,                        -- buyer 挂牌买家流量附加部分缓存命中比例中位数
  above_max_n         INT NOT NULL DEFAULT 0,     -- 探活观测超过生效上限的次数（提示下次抽检复测）
  computed_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);
COMMENT ON TABLE listing_overhead_stats IS '附加量分布与缓存命中的滚动监控（00 A53、A54）：探活观测、买家实际流量 adj 与缓存命中；每小时由 verification.overhead_stats 重算';

INSERT INTO system_settings (key, value, description) VALUES
  ('overhead_unstable_abs',         '1000',   'A53 附加量不固定判定：max − min ≥ max(该值, overhead_unstable_ppm × max)'),
  ('overhead_unstable_ppm',         '100000', 'A53 附加量不固定判定的比例（10%）'),
  ('overhead_cache_window_days',    '7',      'A54 附加部分缓存命中比例与附加量分布的滚动窗口（天）'),
  ('overhead_cache_min_samples',    '20',     'A54 买家实际流量样本少于该值时缓存命中比例取验真值')
ON CONFLICT (key) DO NOTHING;
