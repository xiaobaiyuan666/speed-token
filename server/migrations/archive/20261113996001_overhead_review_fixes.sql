-- 附加量分布上线前的审查修复（00 D25、A60；A53、A54、A55 修订；2026-11-13）。
--
-- （1）旧口径基线重新定基：D18 之前的基线（overhead_baseline_tokens）是「最短请求 10 次的中位数」，D18 起与它比的是多提示词分布的 max。
--      会跳档的上游（最短请求落在低档）第一次按新口径抽检就会被误判「明显变大」并暂停。标记旧口径基线：
--      第一次按新口径实测时只重新定基（基线 = 生效上限 = 本次 max），不判明显变大，写审计 listing.overhead_rebaseline；
--      抽检调度把旧口径挂牌当「待回填」处理（按挂牌 ID 散列到 24 个整点之一排计量抽检），部署后 24 小时内重测完。
--      判定旧口径：基线非空，且生效实测报告不存在或没有每条提示词的值（overhead_prompt_tokens 为 NULL = D18 之前的 V17）。
-- （2）request_meters.overhead_min_in：生效分布 min 的快照。输入侧计数没校准、seller 承担时 adj 夹在 [min, max]（A55（5））。
-- （3）listing_overhead_stats 增加买家流量的不封顶观测（上游输入总量 − 平台计数，只取输入侧已校准、计数完整的请求）
--      与超过上限的笔数；增加 buyer 承担挂牌整体核对的结果（traffic_raw_median 明显高于验真中位数时记风控事件、提前抽检）。
-- （4）缓存命中比例来源增加 3 = 探活（流量不足时优先用探活样本，间隔长、接近冷缓存）；验真值改为 V17 第一个样本（冷缓存保守估计）。

ALTER TABLE listings ADD COLUMN IF NOT EXISTS overhead_baseline_legacy BOOLEAN NOT NULL DEFAULT false;
COMMENT ON COLUMN listings.overhead_baseline_legacy IS '附加量基线是 D18 之前的旧口径（最短请求中位数）：下一次按新口径实测时只重新定基、不判明显变大（00 D25（1））';

UPDATE listings l SET overhead_baseline_legacy = true
 WHERE l.overhead_baseline_tokens IS NOT NULL
   AND NOT EXISTS (SELECT 1 FROM verification_reports r WHERE r.id = l.overhead_report_id AND r.overhead_prompt_tokens IS NOT NULL);

ALTER TABLE request_meters ADD COLUMN IF NOT EXISTS overhead_min_in BIGINT;
COMMENT ON COLUMN request_meters.overhead_min_in IS '请求时命中挂牌的生效附加量分布 min 快照（00 A55（5））：输入侧计数没校准、seller 承担时扣减下限；NULL = 旧行，不设下限';

ALTER TABLE listing_overhead_stats
  ADD COLUMN IF NOT EXISTS traffic_raw_n       INT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS traffic_raw_median  BIGINT,
  ADD COLUMN IF NOT EXISTS traffic_raw_p90     BIGINT,
  ADD COLUMN IF NOT EXISTS traffic_raw_max     BIGINT,
  ADD COLUMN IF NOT EXISTS traffic_above_max_n INT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS buyer_check         SMALLINT,
  ADD COLUMN IF NOT EXISTS buyer_check_at      TIMESTAMPTZ;
COMMENT ON COLUMN listing_overhead_stats.traffic_raw_n IS '窗口内买家流量里可算不封顶附加量观测的笔数（输入侧已校准、计数完整、有上游输入）';
COMMENT ON COLUMN listing_overhead_stats.traffic_raw_median IS '买家流量不封顶观测（上游输入总量 − 平台计数）的中位数；buyer 承担挂牌整体核对用它（00 D25（2））';
COMMENT ON COLUMN listing_overhead_stats.traffic_above_max_n IS '买家流量不封顶观测超过生效上限 max 的笔数（监控；traffic_adj_* 被上限封顶看不到这部分）';
COMMENT ON COLUMN listing_overhead_stats.buyer_check IS 'buyer 承担挂牌整体核对（00 D25（2））：NULL 未核对（样本不足或非 buyer 挂牌）；1 正常；2 偏高（已记风控事件并提前抽检）';

ALTER TABLE listings DROP CONSTRAINT IF EXISTS listings_overhead_cache_source_check;
ALTER TABLE listings ADD CONSTRAINT listings_overhead_cache_source_check CHECK (overhead_cache_source IN (1, 2, 3));
COMMENT ON COLUMN listings.overhead_cache_source IS 'overhead_cache_ppm 的来源：1 验真（V17 第一个样本，冷缓存保守估计）2 买家实际流量中位数 3 探活样本中位数（流量不足时）';

INSERT INTO system_settings (key, value, description) VALUES
  ('overhead_cache_live_min_samples', '5',  'A54 买家流量不足时，探活样本（附加部分缓存命中）达到该数才用探活中位数作生效值，否则用验真第一个样本'),
  ('overhead_buyer_check_min_samples', '20', 'D25 buyer 承担挂牌整体核对：买家流量不封顶观测少于该值时不核对')
ON CONFLICT (key) DO NOTHING;
