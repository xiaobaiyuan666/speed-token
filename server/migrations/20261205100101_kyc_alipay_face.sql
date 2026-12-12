-- 00 D94（2026-11-28）：个人实名改为支付宝「身份验证」（姓名 + 身份证号 + 支付宝刷脸）。
--   identity_verifications 加刷脸状态：face_state 1 刷脸中、2 已通过、3 未完成（超时或未通过）、4 渠道不可用（转人工）；
--   face_certify_id 是支付宝 certify_id（查结果、重新生成二维码用）；face_started_at 是发起时间（30 分钟时限、每日次数从它算）。
--   刷脸中的记录（status 审核中、face_state = 1）不进管理端待审队列，由用户在支付宝里完成或超时后系统处理。
--   系统设置 channel_alipay_certify：开关与跳回页面（复用支付宝支付的应用与证书，没有自己的密钥）。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；加可空列不重写表。
SET LOCAL lock_timeout = '5s';

ALTER TABLE identity_verifications ADD COLUMN IF NOT EXISTS face_state SMALLINT;
ALTER TABLE identity_verifications ADD COLUMN IF NOT EXISTS face_certify_id TEXT;
ALTER TABLE identity_verifications ADD COLUMN IF NOT EXISTS face_started_at TIMESTAMPTZ;
COMMENT ON COLUMN identity_verifications.face_state IS '支付宝刷脸状态（00 D94）：1 刷脸中、2 已通过、3 未完成、4 渠道不可用；NULL 表示没走刷脸';
COMMENT ON COLUMN identity_verifications.face_certify_id IS '支付宝身份验证 certify_id（00 D94）';
COMMENT ON COLUMN identity_verifications.face_started_at IS '发起刷脸的时间（00 D94：30 分钟时限、每日次数）';
CREATE INDEX IF NOT EXISTS identity_verifications_face_pending_idx ON identity_verifications (face_started_at) WHERE face_state = 1;

INSERT INTO system_settings (key, value, default_value, description) VALUES
  ('channel_alipay_certify', '{"enabled": false, "return_url": ""}', '{"enabled": false, "return_url": ""}',
   '00 D94 支付宝身份验证（个人实名刷脸）：复用支付宝支付的应用与证书；在「系统设置 › 渠道与站点」里打开')
ON CONFLICT (key) DO NOTHING;
