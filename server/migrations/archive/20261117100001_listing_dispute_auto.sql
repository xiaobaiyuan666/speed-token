-- 平台自动化第二批「上架免审与抽查、暂停自动重测、争议」（00 D55、A180～A199；方案-自动化与体验优化 Z01、T-O13、Z03、Z02、Z21、Z22、Z23、T-O12）。
--
-- （1）listing_reviews.auto_route：免审开关打开时，系统对这一单的判断（放行 / 转人工及原因），上架审核页顶部「今天自动放行 N、转人工 M、原因分布」读它。
-- （2）listing_audits：免审上架的事后抽查（Z01、T-O13），一张审核单最多一条；结论「无问题 / 强制暂停」。
--      新卖家（卖出能力开通不满 listing_new_seller_days 天）免审的 100% 抽查，抽查结论出来前其对账单不自动锁定（Z10 拦下）。
-- （3）listing_auto_retests：系统暂停（连不上、地址异常、长期无调用、低成功率）后的自动重测进度（Z02），一个挂牌一行，恢复或下架后删除。
-- （4）disputes 加列：auto_triage 系统初筛判断（T-O12 抽屉顶部「系统判断」，Z21 自动处理依据）；auto_rule 系统自动结案用的规则；
--      seller_offer 卖家同意退款（Z22：同意全额 / 部分，部分时买家 48 小时表态）；resubmit_of 自动驳回后补证据重提；
--      seller_comp_amount / seller_comp_entry_id / seller_comp_at 自动退款被复核推翻后平台赔付卖家（营业外支出—赔付）；
--      Z23 裁决证据卡在管理端打开详情时现算（不落库，证据随巡检与复测更新）。disputes 不是热表，加可空列瞬时完成。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；新约束一律 NOT VALID；加的列不带易变默认。

SET LOCAL lock_timeout = '5s';

ALTER TABLE listing_reviews ADD COLUMN auto_route JSONB;
COMMENT ON COLUMN listing_reviews.auto_route IS 'D55 Z01 免审判断：{approved, reasons[], at}；免审开关关闭时为空';

CREATE TABLE listing_audits (
  review_id   BIGINT PRIMARY KEY REFERENCES listing_reviews(id),
  listing_id  BIGINT NOT NULL REFERENCES listings(id),
  seller_id   BIGINT NOT NULL REFERENCES users(id),
  reason      SMALLINT NOT NULL CHECK (reason IN (1, 2)),       -- 1 新卖家（100% 抽）2 按比例随机抽中
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  due_at      TIMESTAMPTZ NOT NULL,                             -- 处理期限（listing_audit_workdays 个工作日）
  result      SMALLINT CHECK (result IN (1, 2)),                -- 1 无问题 2 强制暂停
  handled_by  BIGINT REFERENCES staff(id),
  handled_at  TIMESTAMPTZ,
  note        TEXT,
  CHECK (result IS NULL OR (handled_by IS NOT NULL AND handled_at IS NOT NULL))
);
CREATE INDEX listing_audits_open_idx ON listing_audits (seller_id, due_at) WHERE result IS NULL;
COMMENT ON TABLE listing_audits IS 'D55 Z01 / T-O13 免审上架的事后抽查';

CREATE TABLE listing_auto_retests (
  listing_id      BIGINT PRIMARY KEY REFERENCES listings(id),
  paused_at       TIMESTAMPTZ NOT NULL,                         -- 这一轮暂停的开始时间（换了一轮暂停就重来）
  pause_reason    TEXT NOT NULL,
  attempts        INT NOT NULL DEFAULT 0,
  next_at         TIMESTAMPTZ,                                  -- 下一次自动重测时间
  last_report_id  BIGINT,
  last_at         TIMESTAMPTZ,
  budget_stop_day DATE,                                         -- 当天探针预算用完、停止自动重测的北京日期（卖家页写明）
  reminded_days   INT[] NOT NULL DEFAULT '{}',                  -- 已发过的下架前提醒（第 23、28 天）
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX listing_auto_retests_next_idx ON listing_auto_retests (next_at);
COMMENT ON TABLE listing_auto_retests IS 'D55 Z02 系统暂停后的自动重测进度（不占卖家每天 3 次额度，计入 probe_daily_budget）';

ALTER TABLE disputes
  ADD COLUMN auto_triage          JSONB,
  ADD COLUMN auto_rule            TEXT,
  ADD COLUMN seller_offer         JSONB,
  ADD COLUMN resubmit_of          BIGINT,
  ADD COLUMN seller_comp_amount   BIGINT,
  ADD COLUMN seller_comp_entry_id BIGINT,
  ADD COLUMN seller_comp_at       TIMESTAMPTZ;
ALTER TABLE disputes ADD CONSTRAINT disputes_resubmit_fk FOREIGN KEY (resubmit_of) REFERENCES disputes(id) NOT VALID;
CREATE UNIQUE INDEX disputes_resubmit_uq ON disputes (resubmit_of) WHERE resubmit_of IS NOT NULL;
COMMENT ON COLUMN disputes.auto_triage IS 'D55 Z21 / T-O12 系统初筛判断：逐项异常、建议动作与金额、预勾证据、规则版本';
COMMENT ON COLUMN disputes.auto_rule IS 'D55 Z21 系统自动结案（自动退款 / 自动驳回）的规则名；为空 = 人工裁决或卖家同意';
COMMENT ON COLUMN disputes.seller_offer IS 'D55 Z22 卖家同意退款：{kind: full|partial, amount, at, buyer_deadline, buyer_response: accept|contest|deemed, responded_at, manual_reason}';
COMMENT ON COLUMN disputes.resubmit_of IS 'D55 Z21 被系统自动驳回后买家补证据重提的原争议（每笔只能重提一次）';
COMMENT ON COLUMN disputes.seller_comp_amount IS 'D55 Z21 自动退款被复核认定不该退时平台赔付卖家的金额（微元，结算明细 type = compensation）';

INSERT INTO system_settings (key, value, description) VALUES
  ('listing_audit_ratio_ppm',            '100000',    'D55 Z01 免审上架事后抽查比例（10% = 100000）'),
  ('listing_audit_ratio_new_seller_ppm', '1000000',   'D55 Z01 新卖家（开通不满 listing_new_seller_days 天）免审上架的抽查比例（100%）'),
  ('listing_new_seller_days',            '14',        'D55 Z01 新卖家天数：开通不满这些天的免审上架 100% 抽查、指纹抽检加密到每 2 小时、抽查前对账单不自动锁定'),
  ('listing_audit_workdays',             '3',         'D55 Z01 免审抽查的处理期限（工作日）；卖家有超期未处理的抽查时，其后续挂牌暂停免审'),
  ('auto_listing_retest',                'true',      'D55 Z02 系统暂停（连不上、地址异常、长期无调用、低成功率）后按退避节奏自动重测，通过即恢复（关掉回到卖家自己点重新验真）'),
  ('auto_retest_backoff',                '"30m,2h,6h,24h"', 'D55 Z02 自动重测退避节奏（从暂停起算），之后每天一次直到 pause_max_days 自动下架'),
  ('auto_dispute_forward',               'true',      'D55 Z21 争议提交后系统初筛：既不能自动退款也不能自动驳回的，自动转卖家回应（关掉回到运营手工转卖家）'),
  ('auto_dispute_refund',                'false',     'D55 Z21 元数据直接证明误计费、金额不超过 dispute_auto_refund_max 的争议自动全额退款；默认关闭，待老板确认后打开'),
  ('auto_dispute_reject',                'false',     'D55 Z21 元数据完全正常、买家无说明无材料的争议自动驳回；默认关闭，待老板确认后打开'),
  ('dispute_auto_refund_max',            '50000000',  'D55 Z21 争议自动退款单笔上限（50 元，微元）'),
  ('dispute_auto_refund_count_30d',      '3',         'D55 Z21 同一买家 30 天内自动退款超过这个次数后转人工'),
  ('dispute_auto_refund_listing_7d',     '5',         'D55 Z21 同一挂牌 7 天内自动退款超过这个笔数后转人工并记风控告警'),
  ('dispute_auto_refund_appeal_days',    '7',         'D55 Z21 卖家对争议自动退款申请人工复核的期限（自然日）'),
  ('auto_dispute_seller_agree',          'true',      'D55 Z22 卖家同意退款即按金额冲正结案（关掉后卖家同意也进待裁决，由运营按卖家意见裁决）'),
  ('dispute_offer_hours',                '48',        'D55 Z22 卖家同意部分退款后买家表态期限（小时），不表态视为接受')
ON CONFLICT (key) DO NOTHING;

-- Z03：卖家对「需运营复核才能解除」的暂停（指纹、计量、对账、附加量）补充说明，每轮暂停一条（覆盖）。复核单展示，附加量暂停判断「建议解除」用。
CREATE TABLE listing_pause_notes (
  listing_id BIGINT NOT NULL REFERENCES listings(id),
  paused_at  TIMESTAMPTZ NOT NULL,
  note       TEXT NOT NULL,
  file_keys  TEXT[] NOT NULL DEFAULT '{}',
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (listing_id, paused_at)
);
COMMENT ON TABLE listing_pause_notes IS 'D55 Z03 卖家对需复核暂停的补充说明';
