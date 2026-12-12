-- 底座复核补丁：按第 0 期实测回写后的《技术架构》5.5、5.6 与《00-统一口径》A36（依据 phase0-report V12）
-- 对齐「网关计量为准」的表结构。0001_init.sql 已执行过，不能改，结构变更放在这里。
--
-- 1. request_meters 由「平台计数记录」扩为「网关用量记录」（入账的权威来源），补齐 03 5.5 列出的字段。
--    分区表上 ADD COLUMN 会自动作用到全部现有分区与以后新建的分区。
-- 2. usage_records.usage_source 新增 4 platform_estimated；usage_records.source 改为
--    1 gateway / 2 callback / 3 reconcile（03 5.6）。两列都没有 CHECK，取值在 platform/enum 里，这里只更新列注释。

ALTER TABLE request_meters
  ADD COLUMN call_type            SMALLINT,                       -- enum.Call*：1 chat 2 messages
  ADD COLUMN is_stream            BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN usage_seen           BOOLEAN NOT NULL DEFAULT false, -- 是否从响应（含流式最后一块）读到 usage
  ADD COLUMN upstream_cache_read  BIGINT,
  ADD COLUMN upstream_cache_write BIGINT,
  ADD COLUMN upstream_reasoning   BIGINT,
  ADD COLUMN engine_cost_raw      TEXT,                           -- 响应头 x-litellm-response-cost 原值，没有为 NULL；仅核对
  ADD COLUMN content_forwarded    BOOLEAN NOT NULL DEFAULT false, -- 是否已向买家转发内容
  ADD COLUMN client_disconnected  BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN status_code          SMALLINT,
  ADD COLUMN started_at           TIMESTAMPTZ,                    -- 请求开始时刻（入账取价格与费率快照用）
  ADD COLUMN ended_at             TIMESTAMPTZ,
  ADD COLUMN ttft_ms              INT;

COMMENT ON TABLE request_meters IS
  '网关用量记录：入账的权威来源（A36、V12），同时承载平台计数；不含正文。upstream_in 不含缓存。记录丢失的请求由回调或 SpendLogs 补录，补录时 count_skipped = true';
COMMENT ON COLUMN request_meters.listing_id IS '响应头 x-litellm-model-id 对应的挂牌';
COMMENT ON COLUMN usage_records.usage_source IS
  'enum.Usage*：1 upstream 上游 2 estimated 引擎估算 3 platform 平台计数改判 4 platform_estimated 平台估算（网关、回调、SpendLogs 都没有 usage）';
COMMENT ON COLUMN usage_records.source IS
  'enum.RecordFrom*：1 gateway 网关计量（默认，权威） 2 callback 回调补录 3 reconcile 对账补录';
