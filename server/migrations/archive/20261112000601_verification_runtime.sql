-- verification 模块（03 4.1、5.4；02 第 5 节；00 A19 A21 A23）的运行期字段与自有表。
-- 只改本模块负责的表（verification_reports）并新建本模块自己的表；不改别的模块的表。

-- ---- verification_reports：任务队列状态、范围、加测链、灰区裁决 ----
ALTER TABLE verification_reports
  ADD COLUMN state             SMALLINT NOT NULL DEFAULT 3 CHECK (state BETWEEN 1 AND 5), -- 1 排队 2 执行中 3 已完成 4 已取消 5 出错（平台侧原因，未出结论）
  ADD COLUMN scope             SMALLINT NOT NULL DEFAULT 1 CHECK (scope BETWEEN 1 AND 6), -- 1 全量 2 快速 3 快速+模型身份 4 模型身份抽检 5 计量抽检 6 官方直连分词抽样
  ADD COLUMN requested_by_type SMALLINT NOT NULL DEFAULT 3 CHECK (requested_by_type IN (1, 2, 3)), -- enum.Actor*：1 卖家 2 后台 3 系统
  ADD COLUMN requested_by      BIGINT,
  ADD COLUMN retest_of         BIGINT REFERENCES verification_reports(id),
  ADD COLUMN gray_flag         BOOLEAN NOT NULL DEFAULT false, -- 模型身份灰区（「模型一致性存疑」），不适用免审
  ADD COLUMN error_code        TEXT,                           -- state=5 或检测项失败的主原因类别（给卖家看的类别，不含上游原文）
  ADD COLUMN tokens_used       BIGINT NOT NULL DEFAULT 0,      -- 本次消耗的上游 token（受 verify_token_budget 限制）
  ADD COLUMN not_before        TIMESTAMPTZ NOT NULL DEFAULT now(), -- 计划执行时刻（抽检随机时刻、灰区 2 小时内加测）
  ADD COLUMN channel_at        TIMESTAMPTZ,                    -- 已请求 worker 注册验真 deployment 的时刻
  ADD COLUMN lease_until       TIMESTAMPTZ,                    -- 执行中的租约；过期后可被重新领取
  ADD COLUMN attempts          INT NOT NULL DEFAULT 0,         -- 领取次数，同时作为收尾写入的围栏令牌
  ADD COLUMN note              TEXT,                           -- 发起时的备注（运营手动触发、卖家申请）
  ADD COLUMN decision          SMALLINT CHECK (decision IN (2, 3)), -- 灰区裁决：enum.ApprovalApproved 放行 / ApprovalRejected 不予放行
  ADD COLUMN decision_note     TEXT,
  ADD COLUMN decided_by        BIGINT,
  ADD COLUMN decided_at        TIMESTAMPTZ,
  ADD CONSTRAINT verification_reports_decision_chk CHECK (decision IS NULL OR (decision_note IS NOT NULL AND decided_by IS NOT NULL));

-- 同一 listing 同时只有一个排队或执行中的验真（卖家申请、运营触发、抽检互斥）
CREATE UNIQUE INDEX verification_reports_active_uq ON verification_reports (listing_id) WHERE state IN (1, 2);
CREATE INDEX verification_reports_queue_idx ON verification_reports (not_before) WHERE state IN (1, 2);
-- 卖家申请次数（verify_daily_max）、按触发方式查
CREATE INDEX verification_reports_request_idx ON verification_reports (listing_id, requested_by_type, created_at DESC);
CREATE INDEX verification_reports_gray_idx ON verification_reports (finished_at DESC) WHERE verdict = 3 AND decision IS NULL;

-- ---- 探针调用明细：每次经引擎（或地址复查直连）发出的探针一行 ----
-- 用途：探针日预算（probe_daily_budget）累计、验真报告的费用、结算侧生成 type=probe 的结算明细（02 5.4）。
-- 只有数字和 ID，没有题目和回答正文。
CREATE TABLE verification_probe_calls (
  id                 BIGINT PRIMARY KEY,
  call_id            TEXT NOT NULL UNIQUE,      -- x-litellm-call-id（req_…），引擎回调与 SpendLogs 用它对上
  listing_id         BIGINT NOT NULL REFERENCES listings(id),
  seller_id          BIGINT NOT NULL REFERENCES users(id),
  report_id          BIGINT REFERENCES verification_reports(id),
  self_test_id       BIGINT,
  purpose            SMALLINT NOT NULL CHECK (purpose BETWEEN 1 AND 6), -- 1 上架或变更验真 2 例行抽检 3 探活 4 自测 5 运营或卖家手动、灰区加测 6 地址复查
  check_code         TEXT NOT NULL,             -- V1、V2…
  via_engine         BOOLEAN NOT NULL DEFAULT true,
  stream             BOOLEAN NOT NULL DEFAULT false,
  status_code        INT,
  success            BOOLEAN NOT NULL,
  error_code         TEXT,
  response_id        TEXT,
  in_tokens          BIGINT NOT NULL DEFAULT 0, -- 不含缓存（engine 规范化口径）
  out_tokens         BIGINT NOT NULL DEFAULT 0,
  cache_read_tokens  BIGINT NOT NULL DEFAULT 0,
  cache_write_tokens BIGINT NOT NULL DEFAULT 0,
  price_id           BIGINT,                    -- 计价用的 listing_prices
  cost_micros        BIGINT NOT NULL DEFAULT 0 CHECK (cost_micros >= 0), -- 按挂牌价，平台承担
  engine_cost_micros BIGINT,                    -- 引擎报的 response_cost，只比对
  settle             BOOLEAN NOT NULL DEFAULT true, -- 自测不结算（03 6.2）
  ttft_ms            INT,
  duration_ms        INT,
  created_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX verification_probe_calls_listing_idx ON verification_probe_calls (listing_id, created_at DESC);
CREATE INDEX verification_probe_calls_report_idx ON verification_probe_calls (report_id) WHERE report_id IS NOT NULL;
CREATE INDEX verification_probe_calls_settle_idx ON verification_probe_calls (created_at, id) WHERE settle;

-- ---- 卖家自测（03 6.2：走探针通道，不扣费、不结算，每 listing 每日 self_test_daily_max 次）----
-- prompt、输出是卖家自己的测试内容，只保留 24 小时（verification.run 清理）。
CREATE TABLE verification_self_tests (
  id          BIGINT PRIMARY KEY,
  listing_id  BIGINT NOT NULL REFERENCES listings(id),
  seller_id   BIGINT NOT NULL REFERENCES users(id),
  state       SMALLINT NOT NULL DEFAULT 1 CHECK (state BETWEEN 1 AND 4), -- 1 排队 2 执行中 3 完成 4 出错
  stream      BOOLEAN NOT NULL DEFAULT false,
  prompt      TEXT,
  result      JSONB,
  lease_until TIMESTAMPTZ,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  finished_at TIMESTAMPTZ
);
CREATE INDEX verification_self_tests_listing_idx ON verification_self_tests (listing_id, created_at DESC);
CREATE INDEX verification_self_tests_queue_idx ON verification_self_tests (created_at) WHERE state IN (1, 2);

-- ---- 每日地址复查的状态（02 5.2、4.5 S2 S4 S9）----
CREATE TABLE verification_address_checks (
  asset_id      BIGINT PRIMARY KEY REFERENCES assets(id),
  checked_at    TIMESTAMPTZ NOT NULL,
  resolved_ips  TEXT[] NOT NULL DEFAULT '{}',
  result        SMALLINT NOT NULL CHECK (result BETWEEN 1 AND 5), -- 1 正常 2 命中禁止网段 3 返回重定向 4 无法连接（只记录） 5 地址不合法
  detail        TEXT,                                -- 类别说明，不含上游原文
  change_day    DATE,                                -- 北京日期
  changes_today INT NOT NULL DEFAULT 0,              -- 当日解析结果变化次数（dns_change_alert）
  updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ---- 本模块用到、0002 没有的系统设置（键名由 verification 定，description 注明出处）----
INSERT INTO system_settings (key, value, description) VALUES
  ('speed_outlier_ratio_ppm',      '2000000', '02 5.1 V15 速度画像：输出速度高于基线上界的该倍数进灰区（2 倍，示意）'),
  ('verify_id_uniqueness_n',       '5',       '02 5.1 V3/V12 非流式、流式各调用次数（响应 ID 唯一性与延迟基线共用）'),
  ('verify_rate_probe_seconds',    '30',      '02 5.1 V9 限速探测持续秒数（以声明 RPM 的 50% 发送）'),
  ('verify_channel_wait_minutes',  '15',      '验真 deployment 注册等待上限（分钟），超时记出错、不出结论'),
  ('verify_full_interval_days',    '30',      '02 5.2 全量复验间隔（天）'),
  ('verify_liveness_minutes',      '5',       '02 5.2 轻量探活间隔（分钟）'),
  ('verify_retest_max_minutes',    '120',     '02 5.3 抽检灰区后加测的最晚时间（分钟）'),
  ('verify_long_context_max_tokens','120000', 'V7 长上下文单次最多发送的 token（受 verify_token_budget 约束，1a 简化）'),
  ('tokenizer_tolerance_ppm',      '30000',   'V5 分词指纹与基线的允许偏差（3%，且至少 2 token）'),
  ('fingerprint_weights',          '{"V5": 30, "V6": 25, "V10": 15, "V14": 10, "V15": 20}', '03 4.1 指纹可疑分权重（0–100，配置项，上线后校准）')
ON CONFLICT (key) DO NOTHING;
