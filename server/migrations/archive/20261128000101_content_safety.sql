-- 内容安全（00 D74；《方案-内容安全》）：买家输入在转发前检查，模型输出边生成边检查，命中即中断。
--
-- （1）content_hits：命中与处置记录。正文（输入 + 截至命中的输出，上限 content_safety_body_max_kb）用 KMS 用途 content_hit
--      信封加密成一列 body_enc（crypto.Sealed.Pack，AAD = "content_hit:csh_…"）；没有任何明文列（05 1a-26）。
--      正文满 6 个月（body_purge_at）清除，处置元数据按 content_hit_meta_days（默认 365 天，不低于 190 天）清除；
--      法律保全（legal_hold_until）期间两者都不清。命中正文不作争议证据（D74 第 13 条）。
-- （2）content_hit_view_requests：查看正文的两人审批（D74 第 11 条）：申请人写理由 → 另一位运营批准 → 申请人在
--      content_safety_view_ttl_minutes 内可看一次。审批人不能是申请人。
-- （3）request_meters.safety_blocked：0 无、1 输入命中、2 输出命中（计费按它区分：输入命中不计费，输出命中按实际用量计费）。
-- （4）系统设置「内容安全」分组的默认值。
-- （5）content_safety_words：平台敏感词库（D74 第 16 条第一层，免费、始终开）。网关每 60 秒重新加载启用的词；
--      word 存规范化后的形式（moderation/keyword.Normalize：NFKC、小写、去空白与分隔符），唯一。平台不内置词表，由运营导入。

SET LOCAL lock_timeout = '5s';

CREATE TABLE content_hits (
  id                  BIGINT PRIMARY KEY,
  request_id          TEXT NOT NULL,          -- 买家可见的请求 ID（X-ST-Request-Id）
  call_id             TEXT,                   -- 输出命中时是那次尝试的 litellm_call_id（request_id 或 request_id.N）；输入命中为空
  user_id             BIGINT NOT NULL REFERENCES users(id),
  api_key_id          BIGINT REFERENCES api_keys(id),
  project_id          BIGINT,                 -- 请求时 Key 所属项目；空 = 未分组
  model_code          TEXT NOT NULL,
  listing_id          BIGINT,                 -- 输出命中时实际命中的挂牌；输入命中时只有「模型名@短码」指定了挂牌才有
  seller_id           BIGINT,                 -- 挂牌的卖家（快照）
  call_type           SMALLINT NOT NULL,      -- enum.Call*
  is_stream           BOOLEAN NOT NULL DEFAULT false,
  direction           SMALLINT NOT NULL CHECK (direction IN (1, 2)),        -- 1 输入 2 输出
  stage               SMALLINT NOT NULL CHECK (stage BETWEEN 1 AND 4),      -- 1 输入检查 2 非流式输出 3 流式分段 4 流式结束前检查
  provider            TEXT NOT NULL CHECK (length(provider) BETWEEN 1 AND 32),  -- keyword（词库）/ aliyun（护栏）/ fake
  provider_request_id TEXT CHECK (provider_request_id IS NULL OR length(provider_request_id) <= 128),
  suggestion          TEXT NOT NULL CHECK (suggestion IN ('block', 'mask', 'watch', 'pass')),
  labels              JSONB NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(labels) = 'array'),  -- 服务商标签代码，不含命中词与原文
  risk_level          TEXT CHECK (risk_level IS NULL OR risk_level IN ('none', 'low', 'medium', 'high')),
  body_enc            BYTEA,                  -- 正文密文；清除后为空
  body_chars          INTEGER NOT NULL DEFAULT 0 CHECK (body_chars >= 0),   -- 截断前的正文字数
  body_truncated      BOOLEAN NOT NULL DEFAULT false,
  action              SMALLINT NOT NULL CHECK (action IN (1, 2, 3)),        -- 1 拒绝转发 2 中断输出 3 扣下响应
  client_ip           INET,
  created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
  body_purge_at       TIMESTAMPTZ NOT NULL,   -- created_at + 6 个月（retention.ContentHitBodyPurgeAt）
  body_purged_at      TIMESTAMPTZ,            -- 正文实际清除时间
  legal_hold_until    TIMESTAMPTZ,            -- 法律保全截止；期间正文与元数据都不清除
  hold_reason         TEXT CHECK (hold_reason IS NULL OR length(hold_reason) BETWEEN 1 AND 500),
  hold_by             BIGINT REFERENCES staff(id),
  status              SMALLINT NOT NULL DEFAULT 1 CHECK (status IN (1, 2, 3)),  -- 1 待复核 2 确认违规 3 误判
  reviewed_by         BIGINT REFERENCES staff(id),
  reviewed_at         TIMESTAMPTZ,
  note                TEXT CHECK (note IS NULL OR length(note) <= 500),
  risk_event_id       BIGINT REFERENCES risk_events(id),  -- 重复命中生成的风控事件
  CHECK (body_purged_at IS NULL OR body_enc IS NULL),
  CHECK ((status = 1) = (reviewed_at IS NULL)),
  CHECK ((legal_hold_until IS NULL) = (hold_reason IS NULL))
);
COMMENT ON TABLE content_hits IS '00 D74 内容安全命中与处置记录：正文只以 KMS 信封密文存在于 body_enc（用途 content_hit），6 个月后清除；元数据按 content_hit_meta_days（≥ 190 天）清除；法律保全期间不清除。命中正文不作争议证据';
COMMENT ON COLUMN content_hits.body_enc IS 'crypto.Sealed.Pack()，AAD = content_hit:<csh_…>；明文 JSON {"input","output"}，只在两人审批通过后由 api 进程解密查看（写 kms.decrypt 审计）';
COMMENT ON COLUMN content_hits.labels IS '审核服务的标签代码数组（如 ["contraband"]；词库命中取词条分类），不含命中词与原文';
COMMENT ON COLUMN content_hits.provider IS 'keyword = 平台敏感词库命中；aliyun = 阿里云 AI 安全护栏命中；fake = 开发假实现';
CREATE INDEX content_hits_user_idx ON content_hits (user_id, created_at DESC);
CREATE INDEX content_hits_status_idx ON content_hits (status, created_at DESC);
CREATE INDEX content_hits_request_idx ON content_hits (request_id);
CREATE INDEX content_hits_purge_idx ON content_hits (body_purge_at) WHERE body_enc IS NOT NULL;
CREATE INDEX content_hits_created_idx ON content_hits (created_at);

CREATE TABLE content_hit_view_requests (
  id          BIGINT PRIMARY KEY,
  hit_id      BIGINT NOT NULL REFERENCES content_hits(id) ON DELETE CASCADE,
  applicant   BIGINT NOT NULL REFERENCES staff(id),
  reason      TEXT NOT NULL CHECK (length(reason) BETWEEN 1 AND 500),
  status      SMALLINT NOT NULL DEFAULT 1 CHECK (status IN (1, 2, 3)),  -- enum.Approval*：1 待审批 2 已批准 3 已驳回
  reviewer    BIGINT REFERENCES staff(id),
  review_note TEXT CHECK (review_note IS NULL OR length(review_note) <= 500),
  reviewed_at TIMESTAMPTZ,
  expires_at  TIMESTAMPTZ,                -- 批准时 = reviewed_at + content_safety_view_ttl_minutes
  viewed_at   TIMESTAMPTZ,                -- 申请人查看（解密）的时间；只能看一次
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (reviewer IS NULL OR reviewer <> applicant),
  CHECK ((status = 1) = (reviewer IS NULL)),
  CHECK (status = 2 OR (expires_at IS NULL AND viewed_at IS NULL)),
  CHECK (status <> 2 OR expires_at IS NOT NULL)
);
COMMENT ON TABLE content_hit_view_requests IS '00 D74 第 11 条：查看命中正文的两人审批（申请人 ≠ 审批人；批准后有效期内可看一次）';
CREATE UNIQUE INDEX content_hit_view_requests_pending_uq ON content_hit_view_requests (hit_id, applicant) WHERE status = 1;
CREATE INDEX content_hit_view_requests_status_idx ON content_hit_view_requests (status, created_at);
CREATE INDEX content_hit_view_requests_hit_idx ON content_hit_view_requests (hit_id);

-- （3）计量记录：内容安全命中标记（request_meters 是按月分区的父表，ADD COLUMN 自动带到各分区）
ALTER TABLE request_meters ADD COLUMN IF NOT EXISTS safety_blocked SMALLINT NOT NULL DEFAULT 0 CHECK (safety_blocked IN (0, 1, 2));
COMMENT ON COLUMN request_meters.safety_blocked IS '00 D74 内容安全：0 无 1 输入命中（不转发、不计费） 2 输出命中（中断，按上游实际用量计费）';

-- （4）系统设置
INSERT INTO system_settings (key, value, description) VALUES
  ('content_safety_enabled', 'true', '00 D74 内容安全总开关：开着时 chat / messages / responses 的输入与输出都检查；关掉要另一名超管复核'),
  ('content_safety_fail_mode', '"closed_input_open_output"', '00 D74 第 8 条 审核服务出错或超时时的策略：closed_input_open_output（默认：输入拦截、输出放行并告警）/ closed（都拦）/ open（都放行，只告警）'),
  ('content_safety_input_timeout_ms', '2000', '00 D74 输入检查总超时（毫秒）：超时按失败策略处理'),
  ('content_safety_input_max_chars', '60000', '00 D74 第 4 条 单次请求未命中缓存部分的送检字数上限：超出时优先查最新的消息，计数到指标'),
  ('content_safety_output_enabled', 'true', '00 D74 输出检查开关（流式与非流式）；关掉要另一名超管复核'),
  ('content_safety_stream_first_chars', '150', '00 D74 第 5 条 流式输出首段送检字数'),
  ('content_safety_stream_segment_chars', '500', '00 D74 第 5 条 流式输出之后每段送检字数（加重叠不超过 2000）'),
  ('content_safety_stream_overlap_chars', '50', '00 D74 第 5 条 流式输出相邻两段的重叠字数（小于首段与每段）'),
  ('content_safety_final_timeout_ms', '1500', '00 D74 第 5 条 流式结束前同步检查最后一段的超时（毫秒）'),
  ('content_safety_embed_check', 'false', '00 D74 第 3 条 向量与重排是否检查输入（不生成内容，默认关）'),
  ('content_safety_image_policy', '"allow_unchecked"', '00 D74 第 3 条 请求里有图片或文件时：allow_unchecked（默认：只查文本，图片放行）/ reject（直接拒绝）'),
  ('content_safety_qps_limit', '40', '00 D74 全平台每秒送检次数上限（低于服务商 50 QPS）；拿不到令牌按失败策略处理'),
  ('content_safety_repeat_window_hours', '24', '00 D74 第 12 条 重复命中统计窗口（小时）'),
  ('content_safety_repeat_max', '3', '00 D74 第 12 条 同一用户窗口内命中达到几次生成 L3 风控事件（须人工结论）'),
  ('auto_content_safety_disable_key', 'false', '00 D74 第 12 条 重复命中时自动停用该 Key（默认关；打开后停用即发站内信，写原因、不引用原文、给人工复核入口）'),
  ('content_safety_view_ttl_minutes', '30', '00 D74 第 11 条 查看正文审批通过后的有效期（分钟），期间申请人可看一次'),
  ('content_safety_body_max_kb', '64', '00 D74 第 10 条 命中留存正文（输入 + 截至命中的输出）上限（KB），超出截断'),
  ('content_hit_meta_days', '365', '00 D74 第 10 条 命中处置元数据留存天数（不低于 190 天；正文固定 6 个月清除）'),
  ('content_safety_guard_mode', '"off"', '00 D74 第 16 条 阿里云 AI 安全护栏（第二层，按次收费）：off（默认：只用平台敏感词库）/ sample（按比例抽检，近期命中过的用户全量）/ always（全量）；未配置护栏时只能是 off'),
  ('content_safety_guard_sample_percent', '10', '00 D74 第 16 条 抽检模式下送护栏的请求比例（%，按请求 ID 的 HMAC 取模，可复现）'),
  ('content_safety_guard_watch_days', '7', '00 D74 第 16 条 近几天内有过命中记录的用户，护栏不是 off 时一律全量送检（0 = 不设重点用户）'),
  ('content_safety_guard_price_per_10k', '15', '00 D74 第 16 条 护栏单价（元 / 万次），只用于管理端估算费用')
ON CONFLICT (key) DO NOTHING;

-- （5）平台敏感词库（D74 第 16 条第一层）
CREATE TABLE content_safety_words (
  id         BIGINT PRIMARY KEY,
  word       TEXT NOT NULL CHECK (length(word) BETWEEN 1 AND 64),  -- 规范化后的词（keyword.Normalize），不是原样输入
  category   TEXT NOT NULL CHECK (category IN ('politics', 'porn', 'violence', 'contraband', 'fraud', 'other')),  -- 即命中标签
  enabled    BOOLEAN NOT NULL DEFAULT true,
  note       TEXT CHECK (note IS NULL OR length(note) <= 200),
  created_by BIGINT REFERENCES staff(id),
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
COMMENT ON TABLE content_safety_words IS '00 D74 第 16 条 平台敏感词库：网关进程内多模式匹配，输入输出都查，每 60 秒重新加载启用的词；word 是规范化后的形式且唯一；分类即命中标签';
CREATE UNIQUE INDEX content_safety_words_word_uq ON content_safety_words (word);
CREATE INDEX content_safety_words_enabled_idx ON content_safety_words (category) WHERE enabled;
CREATE INDEX content_safety_words_created_idx ON content_safety_words (created_at DESC);
