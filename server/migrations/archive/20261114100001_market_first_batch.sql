-- 竞品借鉴第一批（00 D37、A77；《竞品借鉴-词元所》第一批第 2～4 项）。
--
-- （1）输出吞吐：listing_stats_5m 按桶累加「流式、成功、买家没中途断开、可见输出 ≥ 20 token」的请求的可见输出 token 与生成耗时
--      （结束时刻 − 首个内容分片时刻，毫秒），吞吐 = Σ token × 1000 ÷ Σ 耗时（按 token 加权，即总 token ÷ 总生成时间）。
--      写入方 billing 入账（statsAcc 批量累加，一桶一条 UPSERT，不加语句）；listing_metrics 按窗口算出 out_tps_milli（token/s × 1000）与样本数 tput_n。
-- （2）挂牌数据政策：listings.data_policy（JSONB，卖家自报；NULL = 未声明），键与采购单 data_terms 相同：
--      retention（none 不留存 / temporary 临时留存 / stored 长期留存）、retention_days、training（true / false）、region（domestic 境内 / overseas 境外）、
--      policy_url（厂商或卖家政策链接，https）、note；每个键缺省或 null = 该项未声明。
--      在售、暂停的挂牌改得「对买家更不利」时按承担方式切换的规则公示 price_raise_notice_hours（24 小时）再生效：写 data_policy_pending + data_policy_effective_at，
--      读的时候到点即视为生效（不需要任务）；其他变更立即生效。data_policy_updated_at 是最近一次生效变更的时间（买家端显示「更新于」）。

-- （3）加锁（00 A80（7））：整份迁移在一个事务里，先按「listings → listing_stats_5m → listing_metrics」的顺序一次性拿锁，
--      与入账事务的加锁顺序一致（入账先读 listings、最后写 listing_stats_5m；聚合先读 listing_stats_5m 再写 listing_metrics），
--      避免「迁移锁着统计表等 listings、入账读过 listings 等统计表」的互锁；lock_timeout 5 秒拿不到就失败，不让在线流量排队等它，重跑即可。
--      新列的 CHECK：统计表四个新列不加（写入方只做累加，不会为负；加了要逐分区扫描验证、整段持有排他锁）；
--      listings 上的约束用 NOT VALID（新列全是 NULL，存量行必然满足；之后新写的行照常检查），同样不扫表。

SET LOCAL lock_timeout = '5s';
LOCK TABLE listings, listing_stats_5m, listing_metrics IN ACCESS EXCLUSIVE MODE;

ALTER TABLE listing_stats_5m
  ADD COLUMN tput_out_tokens BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN tput_gen_ms     BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN tput_n          INT    NOT NULL DEFAULT 0,
  ADD COLUMN tput_burst_n    INT    NOT NULL DEFAULT 0;

COMMENT ON COLUMN listing_stats_5m.tput_out_tokens IS '吞吐样本的可见输出 token 合计（流式、成功、未中途断开、可见输出 ≥ 20 token；不含不可见的推理 token）';
COMMENT ON COLUMN listing_stats_5m.tput_gen_ms IS '吞吐样本的生成耗时合计（毫秒）= Σ（结束 − 首个内容分片）';
COMMENT ON COLUMN listing_stats_5m.tput_n IS '吞吐样本数';
COMMENT ON COLUMN listing_stats_5m.tput_burst_n IS '被当作伪流式丢弃的吞吐样本数（可见输出够、首字后发完的速度超过 5000 token/s，多半是上游整段生成完再一次性吐出）';

ALTER TABLE listing_metrics
  ADD COLUMN out_tps_milli INT,
  ADD COLUMN tput_n        INT NOT NULL DEFAULT 0;

COMMENT ON COLUMN listing_metrics.out_tps_milli IS '输出吞吐（token/s × 1000）= Σ tput_out_tokens × 1000 × 1000 ÷ Σ tput_gen_ms；没有样本为 NULL';
COMMENT ON COLUMN listing_metrics.tput_n IS '吞吐样本数（对外展示按 market_min_samples 门槛）';

ALTER TABLE listings
  ADD COLUMN data_policy              JSONB,
  ADD COLUMN data_policy_pending      JSONB,
  ADD COLUMN data_policy_effective_at TIMESTAMPTZ,
  ADD COLUMN data_policy_updated_at   TIMESTAMPTZ,
  ADD CONSTRAINT listings_data_policy_obj_chk CHECK (data_policy IS NULL OR jsonb_typeof(data_policy) = 'object') NOT VALID,
  ADD CONSTRAINT listings_data_policy_pending_obj_chk CHECK (data_policy_pending IS NULL OR jsonb_typeof(data_policy_pending) = 'object') NOT VALID,
  ADD CONSTRAINT listings_data_policy_pending_chk CHECK ((data_policy_pending IS NULL) = (data_policy_effective_at IS NULL)) NOT VALID;

COMMENT ON COLUMN listings.data_policy IS '数据政策（卖家自报，D37）：{retention, retention_days, training, region, policy_url, note}；NULL = 未声明。平台采购挂牌为 NULL 时取采购单 data_terms';
COMMENT ON COLUMN listings.data_policy_pending IS '公示中的数据政策（对买家更不利的变更，到 data_policy_effective_at 生效；读时到点即视为生效）。空对象 {} = 撤回全部声明';
