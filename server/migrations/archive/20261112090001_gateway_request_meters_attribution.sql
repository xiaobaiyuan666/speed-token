-- gateway：request_meters 补齐归属与路由字段（README「模块实现记录 · gateway」）。
--
-- 平台 Key 不同步给引擎（00 A41），回调和 SpendLogs 只能对应到买家；「具体是哪把平台 Key」只有网关知道，
-- 由网关用量记录按 call id 记下（README「引擎侧用户 Key」）。入账（billing）还需要调用 IP、是否指定挂牌（02 8.6 超支规则区分
-- 智能路由与指定挂牌）、网关层重试的归并前缀（02 7.3：<请求ID>.1、.2 按前缀归并）。
-- 分区表 ADD COLUMN 会作用到全部现有与以后的分区。

ALTER TABLE request_meters
  ADD COLUMN user_id            BIGINT,                          -- 买家（users.id）；Key 鉴权前被拒绝的请求不写记录
  ADD COLUMN api_key_id         BIGINT,                          -- 平台 Key（api_keys.id）
  ADD COLUMN client_ip          INET,
  ADD COLUMN base_request_id    TEXT,                            -- 买家可见的请求 ID（X-ST-Request-Id）；网关重试时 request_id = base_request_id || '.' || attempt
  ADD COLUMN attempt            SMALLINT NOT NULL DEFAULT 0,     -- 0 首次；网关层重试 1、2
  ADD COLUMN pinned             BOOLEAN NOT NULL DEFAULT false,  -- 模型@短码 指定挂牌
  ADD COLUMN restricted         BOOLEAN NOT NULL DEFAULT false,  -- 受约束选路（网关选定挂牌，以挂牌 ID 调用）
  ADD COLUMN protocol_converted BOOLEAN NOT NULL DEFAULT false,  -- /v1/messages 回落到 openai 协议挂牌
  ADD COLUMN max_tokens_capped  INT,                             -- 低余额时注入的输出上限；未注入为 NULL
  ADD COLUMN error_code         TEXT;                            -- 给买家的平台错误码（A16）；成功为 NULL

CREATE INDEX request_meters_base_idx ON request_meters (base_request_id);
CREATE INDEX request_meters_user_idx ON request_meters (user_id, created_at);

COMMENT ON COLUMN request_meters.created_at IS '分区键；网关写入时取请求开始时刻（与 started_at 相同），重复投递按 (request_id, created_at) 去重';
