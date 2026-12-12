-- market：行情聚合需要的补充列（03 2.1、5.4；00 A09、A34）。
--
-- listing_stats_5m.reversed_related_tokens：因 related_party、self_purchase 被全额冲正的成交的 token 数（输入 + 输出）。
--   文档只有 reversed_related_n（条数），只能从请求数、成功数里剔除，成交量（token）剔除不了；补这一列后
--   行情成交量 = in_tokens + out_tokens − reversed_related_tokens。写入方与 reversed_related_n 相同（生成全额冲正的模块，
--   在原请求所在的桶上累加），见 README「跨模块需求」。
-- listing_metrics_history 按天快照，北京时间自然日；查询按 (listing_id, day) 取。

ALTER TABLE listing_stats_5m
  ADD COLUMN reversed_related_tokens BIGINT NOT NULL DEFAULT 0 CHECK (reversed_related_tokens >= 0);

CREATE INDEX listing_stats_5m_bucket_idx ON listing_stats_5m (bucket_start);
CREATE INDEX listing_metrics_history_day_idx ON listing_metrics_history (day);
CREATE INDEX disclosure_versions_code_idx ON disclosure_versions (code, effective_from DESC);
