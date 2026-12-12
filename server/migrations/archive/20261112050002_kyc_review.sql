-- kyc 模块：实名记录补充字段与审核时间线（02 1.2、4.1；00 A02；04 P15 实名表单、P19 实名审核）。
--
-- identity_verifications 补：
--   valid_until        证件有效期截止日（北京日期，含当日）；NULL 表示长期有效。kyc.expire_check 据此 APPROVED → EXPIRED。
--   legal_person_name  企业法定代表人姓名；operator_* 企业经办人（04 P15 企业表单必填）。
--   manual_reason      转人工原因：enterprise 企业一律人工 / provider_not_called 渠道未调用（开发替身）/
--                      provider_failed 核验不通过 / related_hit 关联检查命中 / auto_pass_off 自动通过已关闭。
--   expire_reason      EXPIRED 的原因：changed 实名信息变更（提交新记录）/ id_expired 证件过期。
--   supplement_note、supplemented_at  NEED_MORE → PENDING 时用户的补充说明与时间。
--   auto_approved      第三方核验通过后系统自动 APPROVED（P19「已通过」页签标「自动」）。
--   idem_key、idem_hash  提交接口的 Idempotency-Key 与请求体摘要（同键不同体返回 409 idempotency_conflict）。
-- 同一用户同时只能有一条 PENDING / NEED_MORE 记录（部分唯一索引，挡并发重复提交）。
--
-- identity_verification_events：每次状态迁移一行（P19 抽屉「审核记录」时间线）。只追加，不改行。

ALTER TABLE identity_verifications
  ADD COLUMN valid_until       DATE,
  ADD COLUMN legal_person_name TEXT,
  ADD COLUMN operator_name     TEXT,
  ADD COLUMN operator_phone    TEXT,
  ADD COLUMN operator_email    TEXT,
  ADD COLUMN manual_reason     TEXT CHECK (manual_reason IN ('enterprise', 'provider_not_called', 'provider_failed', 'related_hit', 'auto_pass_off')),
  ADD COLUMN expire_reason     TEXT CHECK (expire_reason IN ('changed', 'id_expired')),
  ADD COLUMN supplement_note   TEXT,
  ADD COLUMN supplemented_at   TIMESTAMPTZ,
  ADD COLUMN auto_approved     BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN idem_key          TEXT,
  ADD COLUMN idem_hash         TEXT,
  ADD CONSTRAINT identity_verifications_expired_reason_ck CHECK (status <> 5 OR expire_reason IS NOT NULL);

CREATE UNIQUE INDEX identity_verifications_open_uq ON identity_verifications (user_id) WHERE status IN (1, 2);
CREATE UNIQUE INDEX identity_verifications_idem_uq ON identity_verifications (user_id, idem_key) WHERE idem_key IS NOT NULL;
CREATE INDEX identity_verifications_hash_idx ON identity_verifications (id_no_hash);
CREATE INDEX identity_verifications_valid_idx ON identity_verifications (valid_until) WHERE status = 3 AND valid_until IS NOT NULL;

CREATE TABLE identity_verification_events (
  id              BIGINT PRIMARY KEY,
  verification_id BIGINT NOT NULL REFERENCES identity_verifications(id),
  action          TEXT NOT NULL CHECK (action IN ('submit', 'supplement', 'approve', 'reject', 'request_info', 'expire', 'provider_result')),
  from_status     SMALLINT,          -- 提交时为空
  to_status       SMALLINT NOT NULL,
  actor_type      SMALLINT NOT NULL, -- enum.Actor*
  actor_id        BIGINT,
  opinion         TEXT,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX identity_verification_events_idx ON identity_verification_events (verification_id, created_at);

-- 02 4.1 第 1 条：个人实名经第三方核验通过的系统直接置为已通过（kyc_individual_auto_pass，默认开）。
INSERT INTO system_settings (key, value, description) VALUES
  ('kyc_individual_auto_pass', 'true', '个人实名第三方核验通过且关联检查无命中时自动 APPROVED（02 4.1；默认开）')
ON CONFLICT (key) DO NOTHING;
