-- 关联账户识别与采购发起人关联拦截（00 D46、A112）。
--
-- （1）identity_signals 新增 kind 6 注册 / 登录 IP 网段（IPv4 /24、IPv6 /64）、7 UA 摘要、8 手机号，都只存 HMAC；
--      加 value_hint：只存脱敏提示（网段前两段、UA 的「浏览器 主版本 / 系统」、手机号前 3 后 4 位），管理端展示用，可空。
-- （2）users.invited_by：邀请人（注册时带 invite_code，只记录关系供关联识别，不发奖励）。
-- （3）staff_identities：员工账号绑定的个人信息（手机号、身份证号只存 HMAC 与尾号；可绑一个本人的平台账号），超管维护。
-- （4）account_groups / account_group_members：关联账户组（并查集的结果；只存成员 ≥ 2 的组，一个账号或员工至多一个组）。
--      account_group_events：组的变化时间线（并入、移出、成组、解散、人工确认）。
-- （5）account_suspects：弱信号（同 IP、同网段、同 UA、邀请关系）得分达到阈值的「疑似关联」账号对，待人工确认 / 驳回；
--      确认后视同强信号并组。
-- （6）account_signal_exclusions：超管判定为公共信号（网吧电脑、公司共用收款账户等）的强信号值，并组时忽略。
-- （7）account_group_trades：买卖双方同组的成交（视同自买）在行情 / 等级 / 可信报告统计里的剔除标记，
--      对 listing_stats_5m.reversed_related_n / reversed_related_tokens 的累加由它对账（加一次、减一次），不改网关与入账热路径。
-- （8）account_group_state：增量更新的水位与最近一次全量重建。
-- （9）purchase_orders.related_hit：提交时发现供应商与发起运营人员（或其关联方）同组的命中说明；非空即需超管审批。
-- 全部由 risk 包（risk/acctgroup）读写；market（等级、报告）、procurement（提交、审批）只读。

SET LOCAL lock_timeout = '5s';

ALTER TABLE identity_signals ADD COLUMN value_hint TEXT;
COMMENT ON COLUMN identity_signals.kind IS '1 设备 2 登录 IP 3 支付账户 4 上游主机名 5 调用 IP 6 IP 网段 7 UA 摘要 8 手机号';

ALTER TABLE users ADD COLUMN invited_by BIGINT;
ALTER TABLE users ADD CONSTRAINT users_invited_by_fk FOREIGN KEY (invited_by) REFERENCES users(id) NOT VALID;

ALTER TABLE purchase_orders ADD COLUMN related_hit JSONB;

CREATE TABLE staff_identities (
  staff_id       BIGINT PRIMARY KEY REFERENCES staff(id),
  linked_user_id BIGINT REFERENCES users(id), -- 员工本人的平台账号（可空）
  phone_hash     TEXT,
  phone_tail     TEXT,
  id_no_hash     TEXT,                        -- 与 identity_verifications.id_no_hash 同一 HMAC 标签（id_no）
  id_no_tail     TEXT,
  updated_by     BIGINT NOT NULL REFERENCES staff(id),
  updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE account_groups (
  id           BIGINT PRIMARY KEY,
  status       SMALLINT NOT NULL DEFAULT 1 CHECK (status IN (1, 2)), -- 1 有效 2 已解散
  user_count   INT NOT NULL DEFAULT 0,
  staff_count  INT NOT NULL DEFAULT 0,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  dissolved_at TIMESTAMPTZ
);
CREATE INDEX account_groups_status_idx ON account_groups (status, updated_at DESC);

CREATE TABLE account_group_members (
  node_kind SMALLINT NOT NULL CHECK (node_kind IN (1, 2)), -- 1 用户 2 员工
  node_id   BIGINT NOT NULL,
  group_id  BIGINT NOT NULL REFERENCES account_groups(id),
  joined_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (node_kind, node_id)
);
CREATE INDEX account_group_members_group_idx ON account_group_members (group_id);

CREATE TABLE account_group_events (
  id         BIGINT PRIMARY KEY,
  group_id   BIGINT NOT NULL,
  action     TEXT NOT NULL,      -- formed / joined / left / dissolved / suspect_confirmed / signal_excluded / signal_restored
  node_kind  SMALLINT,
  node_id    BIGINT,
  detail     JSONB NOT NULL DEFAULT '{}',
  actor_type SMALLINT NOT NULL,  -- enum.Actor*
  actor_id   BIGINT,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX account_group_events_group_idx ON account_group_events (group_id, created_at);

CREATE TABLE account_suspects (
  id              BIGINT PRIMARY KEY,
  user_a          BIGINT NOT NULL REFERENCES users(id),
  user_b          BIGINT NOT NULL REFERENCES users(id),
  score           INT NOT NULL,
  evidence        JSONB NOT NULL DEFAULT '[]', -- [{signal, weight}]，不含哈希原值
  status          SMALLINT NOT NULL DEFAULT 1 CHECK (status IN (1, 2, 3)), -- 1 待确认 2 已确认（并组）3 已驳回
  dismissed_score INT,          -- 驳回时的得分：之后得分更高（出现新信号）才重新待确认
  decided_by      BIGINT REFERENCES staff(id),
  decided_at      TIMESTAMPTZ,
  decision_note   TEXT,
  detected_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (user_a < user_b),
  UNIQUE (user_a, user_b)
);
CREATE INDEX account_suspects_status_idx ON account_suspects (status, detected_at DESC);
CREATE INDEX account_suspects_b_idx ON account_suspects (user_b);

CREATE TABLE account_signal_exclusions (
  signal_key TEXT PRIMARY KEY,  -- 类别:HMAC（与并组用的键相同，不是原值）
  category   TEXT NOT NULL,
  reason     TEXT NOT NULL,
  created_by BIGINT NOT NULL REFERENCES staff(id),
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE account_group_trades (
  usage_record_id BIGINT PRIMARY KEY,
  entry_id        BIGINT NOT NULL,
  listing_id      BIGINT NOT NULL,
  bucket_start    TIMESTAMPTZ NOT NULL,
  tokens          BIGINT NOT NULL,
  seller_id       BIGINT NOT NULL,
  buyer_id        BIGINT NOT NULL,
  group_id        BIGINT NOT NULL,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX account_group_trades_entry_idx ON account_group_trades (entry_id);
CREATE INDEX account_group_trades_seller_idx ON account_group_trades (seller_id, created_at);

CREATE TABLE account_group_state (
  id               SMALLINT PRIMARY KEY CHECK (id = 1),
  watermark        TIMESTAMPTZ,
  last_full_at     TIMESTAMPTZ,
  last_full_nodes  INT,
  last_full_groups INT
);
INSERT INTO account_group_state (id) VALUES (1);
