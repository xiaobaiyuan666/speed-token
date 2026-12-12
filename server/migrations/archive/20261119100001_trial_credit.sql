--
-- （1）三个系统设置：金额（填 0 关闭）、同一注册 IP 每天最多发几次、全平台每天合计封顶。
-- （2）trial_credit_grants：每个新注册账号一行（发了或没发都记），用于单设备一次、单 IP 每天上限、单日封顶的判断，
--      以及运营总览「近 7 天体验额度」和被拦次数（skip_reason，只记录不处置）。
--      本表只在注册事务里写；上线前注册的老账号没有行，也不补发。
-- 额度走现有赠送余额科目（wallet_transactions ledger=gift、type=gift、ref_type=gift_grant、ref_id=user_id），
-- 赠送规则不变：只能用于自营挂牌、不可退、不可结算、不过期；发放不出凭证，消费时记 销售费用—赠送余额消耗。

SET LOCAL lock_timeout = '5s';

INSERT INTO system_settings (key, value, description) VALUES
  ('trial_credit_amount',      '1000000',   'D67 新用户体验额度（微元，1 元）；注册即发、只能用于自营挂牌、不可退不过期；填 0 关闭。老板 2026-11-17 拍板'),
  ('trial_credit_ip_daily',    '3',         'D67 同一注册 IP 每天（北京时间）最多发放体验额度的次数，超过的照常注册、不发'),
  ('trial_credit_daily_total', '300000000', 'D67 全平台每天（北京时间）体验额度发放合计上限（微元，300 元），当天发完后照常注册、不发')
ON CONFLICT (key) DO NOTHING;

CREATE TABLE trial_credit_grants (
  user_id     BIGINT PRIMARY KEY REFERENCES users(id),
  amount      BIGINT NOT NULL CHECK (amount >= 0), -- 实际发放额（微元）；0 = 没发
  skip_reason TEXT,                                -- 没发的原因：disabled / no_device / device / ip_daily / daily_total；发了为空
  device_hash TEXT,                                -- X-ST-Device-Id 的 HMAC（与 identity_signals 设备信号同一算法）
  ip_hash     TEXT,                                -- 注册 IP 的 HMAC（与 identity_signals 登录 IP 同一算法）
  created_at  TIMESTAMPTZ NOT NULL,
  CHECK ((amount > 0) = (skip_reason IS NULL))
);
CREATE INDEX trial_credit_grants_created_idx ON trial_credit_grants (created_at);
CREATE INDEX trial_credit_grants_device_idx ON trial_credit_grants (device_hash) WHERE amount > 0;
CREATE INDEX trial_credit_grants_ip_idx ON trial_credit_grants (ip_hash, created_at) WHERE amount > 0;

COMMENT ON TABLE trial_credit_grants IS 'D67 新用户体验额度发放记录（注册事务内写，每个新账号一行，发了或没发都记）';
