-- 兑换码与邀请奖励（00 A390；《方案-对标补齐》第 1 档「兑换码、邀请返利」）。
--
-- 都只发赠送余额，赠送规则不变：只能用于自营挂牌、不可退、不可结算、不可转入其他科目；发放不出凭证，消费时记 销售费用—赠送余额消耗。
-- 防刷统一用关联账户识别（risk/acctgroup 的赠金拦截：同组、疑似关联、同设备、现算弱信号得分 ≥ 60），只决定「不发」，不处罚。
--
-- （1）coupon_batches：运营建的兑换码批次（每码金额、有效期、码数、每人限一次、可选只限新用户、可选须首次实付后才能兑）。
-- （2）coupon_codes：一码一行，只存 SHA-256（16 位随机码约 79 位熵，与 API Key 的 key_hash 同口径不加盐）与尾号 4 位；明文只在建批次的响应里返回一次。
--      每人每批一次由 UNIQUE (batch_id, redeemed_by) 保证；兑换在批次咨询锁里做，同批次的关联判断不会并发漏掉。
-- （3）coupon_denials：被拦的兑换（关联、条件不符），管理端看拦截次数；只记原因与证据，不记明文码。
-- （4）referral_rewards：每个被邀请人至多一行（发了或没发都记）。由定时任务 promo.referral_rewards 在被邀请人
--      首次实付（单笔到账 ≥ referral_min_recharge）10 分钟后判断并发放；状态 1 已发 2 未发（skip_reason）。
--      邀请人本人从没有过充值到账的，邀请人那份不发（inviter_amount = 0，inviter_skip_reason = inviter_unpaid），被邀请人照发
--      （02 8.5 第 5 条「赠送金额在手机号验证 + 首次实付之后发放」对双方都适用）。
-- （5）六个系统设置：两份奖励金额、首次实付下限、单个邀请人每天 / 每月次数上限、全平台每天合计上限。

SET LOCAL lock_timeout = '5s';

INSERT INTO system_settings (key, value, description) VALUES
  ('referral_inviter_reward',      '2000000',   '00 A390 邀请奖励：邀请人每邀请成功一人得到的赠送余额（微元，2 元）；被邀请人首次实付后发；只能用于自营挂牌、不可退；两份金额都填 0 关闭邀请奖励'),
  ('referral_invitee_reward',      '2000000',   '00 A390 邀请奖励：被邀请人首次实付后得到的赠送余额（微元，2 元）'),
  ('referral_min_recharge',        '10000000',  '00 A390 邀请奖励：算作「首次实付」的单笔充值到账下限（微元，10 元）'),
  ('referral_inviter_daily_max',   '5',         '00 A390 邀请奖励：同一邀请人每天（北京时间）最多得奖励的次数，超过的这一对都不发'),
  ('referral_inviter_monthly_max', '30',        '00 A390 邀请奖励：同一邀请人每个自然月（北京时间）最多得奖励的次数，超过的这一对都不发'),
  ('referral_daily_total',         '500000000', '00 A390 邀请奖励：全平台每天（北京时间）发放合计上限（微元，500 元，邀请人 + 被邀请人），当天发完后不发')
ON CONFLICT (key) DO NOTHING;

CREATE TABLE coupon_batches (
  id             BIGINT PRIMARY KEY,
  name           TEXT NOT NULL,
  amount         BIGINT NOT NULL CHECK (amount > 0),                -- 每个码兑换的赠送余额（微元）
  total_count    INT NOT NULL CHECK (total_count BETWEEN 1 AND 10000),
  redeemed_count INT NOT NULL DEFAULT 0 CHECK (redeemed_count >= 0),
  valid_from     TIMESTAMPTZ NOT NULL,
  valid_to       TIMESTAMPTZ NOT NULL,
  new_users_only BOOLEAN NOT NULL DEFAULT false,                    -- 只限注册不满 new_user_days 天的账号
  new_user_days  INT NOT NULL DEFAULT 30 CHECK (new_user_days BETWEEN 1 AND 365),
  require_paid   BOOLEAN NOT NULL DEFAULT true,                     -- 须有过充值到账才能兑（02 8.5 第 5 条；默认开）
  status         SMALLINT NOT NULL DEFAULT 1 CHECK (status IN (1, 2)), -- 1 有效 2 已停用
  note           TEXT,
  created_by     BIGINT NOT NULL REFERENCES staff(id),
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  disabled_by    BIGINT REFERENCES staff(id),
  disabled_at    TIMESTAMPTZ,
  disable_reason TEXT,
  CHECK (valid_to > valid_from)
);
CREATE INDEX coupon_batches_created_idx ON coupon_batches (created_at DESC);

CREATE TABLE coupon_codes (
  id          BIGINT PRIMARY KEY,
  batch_id    BIGINT NOT NULL REFERENCES coupon_batches(id),
  code_hash   TEXT NOT NULL UNIQUE,
  code_tail   TEXT NOT NULL,
  redeemed_by BIGINT REFERENCES users(id),
  redeemed_at TIMESTAMPTZ,
  UNIQUE (batch_id, redeemed_by),
  CHECK ((redeemed_by IS NULL) = (redeemed_at IS NULL))
);
CREATE INDEX coupon_codes_user_idx ON coupon_codes (redeemed_by, redeemed_at DESC) WHERE redeemed_by IS NOT NULL;

CREATE TABLE coupon_denials (
  id         BIGINT PRIMARY KEY,
  batch_id   BIGINT NOT NULL REFERENCES coupon_batches(id),
  user_id    BIGINT NOT NULL REFERENCES users(id),
  reason     TEXT NOT NULL,           -- related / not_new_user / unpaid
  evidence   JSONB,                   -- 关联命中（原因、得分、弱信号明细），不含哈希与原值
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX coupon_denials_batch_idx ON coupon_denials (batch_id, created_at DESC);

CREATE TABLE referral_rewards (
  id                  BIGINT PRIMARY KEY,
  inviter_id          BIGINT NOT NULL REFERENCES users(id),
  invitee_id          BIGINT NOT NULL UNIQUE REFERENCES users(id),
  order_id            BIGINT,                 -- 触发的充值订单（首次单笔到账 ≥ 下限）
  status              SMALLINT NOT NULL CHECK (status IN (1, 2)), -- 1 已发 2 未发
  skip_reason         TEXT,                   -- 未发原因：disabled / related / inviter_inactive / invitee_inactive / inviter_daily / inviter_monthly / daily_total
  inviter_amount      BIGINT NOT NULL DEFAULT 0 CHECK (inviter_amount >= 0),
  invitee_amount      BIGINT NOT NULL DEFAULT 0 CHECK (invitee_amount >= 0),
  inviter_skip_reason TEXT,                   -- 已发但邀请人那份没发的原因：inviter_unpaid
  evidence            JSONB,                  -- related 时的关联命中
  created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK ((status = 2) = (skip_reason IS NOT NULL)),
  CHECK (status = 1 OR (inviter_amount = 0 AND invitee_amount = 0))
);
CREATE INDEX referral_rewards_inviter_idx ON referral_rewards (inviter_id, created_at DESC);
CREATE INDEX referral_rewards_created_idx ON referral_rewards (created_at DESC);
CREATE INDEX users_invited_by_idx ON users (invited_by) WHERE invited_by IS NOT NULL;

COMMENT ON TABLE coupon_batches IS '00 A390 兑换码批次（兑赠送余额：只能用于自营、不可退）';
COMMENT ON TABLE coupon_codes IS '00 A390 兑换码：只存 SHA-256 与尾号，明文只在建批次时返回一次';
COMMENT ON TABLE referral_rewards IS '00 A390 邀请奖励：每个被邀请人至多一行，被邀请人首次实付后由定时任务判断发放';
