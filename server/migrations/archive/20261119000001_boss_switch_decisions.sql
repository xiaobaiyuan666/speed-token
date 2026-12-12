--
-- （1）打开：Z01 上架免审 listing_auto_approve（卖家开通满 14 天的门槛 auto_approve_min_days 不变）、
--      Z13 结算申请系统初审 auto_settle_approve、Z15 集中度自动放行 auto_concentration_clear（35 天 / 1.5 倍 / 3 倍照现值）、
--      Z16 充值退款系统直接退 auto_refund_approve、Z21 争议自动退款 auto_dispute_refund 与自动驳回 auto_dispute_reject。
--      各项阈值与资金类单日熔断额照现值，不改。

SET LOCAL lock_timeout = '5s';

UPDATE system_settings s
   SET value = CASE WHEN s.value = s.default_value THEN 'true'::jsonb ELSE s.value END,
       default_value = 'true'::jsonb,
       description = d.description
  FROM (VALUES
    ('listing_auto_approve',
     'A22 / D55 Z01 验真通过且满足免审条件的挂牌系统直接上架、事后抽查；卖家开通卖出能力须满 auto_approve_min_days 天。老板 2026-11-17 确认默认打开（D65）'),
    ('auto_settle_approve',
     'D56 Z13 结算申请系统初审：< settle_review_threshold、发票查验一致、风险项全绿、非首次结算、非账户首次收款等全满足时自动通过到待付款（付款仍人工）。老板 2026-11-17 确认默认打开（D65）；发票查验渠道接入前查不出「一致」，实际仍全部人工首审'),
    ('auto_concentration_clear',
     'D59 Z15 集中度命中时，同一买卖对 concentration_clear_days 天内有人工复核放行结论、之后没有新关联信号、本笔 ≤ 1.5 倍、累计 ≤ 3 倍的由系统引用原结论自动放行。反洗钱判断；老板 2026-11-17 确认默认打开（D65）'),
    ('auto_refund_approve',
     'D56 Z16 小额在线退款（≤ refund_auto_max、非重点审核、无争议欠款风控等）系统直接调渠道原路退，不经财务审核。老板 2026-11-17 确认默认打开（D65）'),
    ('auto_dispute_refund',
     'D55 Z21 元数据直接证明误计费、金额不超过 dispute_auto_refund_max 的争议自动全额退款（卖家复核推翻时平台赔付）。老板 2026-11-17 确认默认打开（D65）'),
    ('auto_dispute_reject',
     'D55 Z21 元数据完全正常、买家无说明无材料的争议自动驳回（买家可申请人工复核）。老板 2026-11-17 确认默认打开（D65）')
  ) AS d(key, description)
 WHERE s.key = d.key;

UPDATE system_settings s
   SET description = d.description
  FROM (VALUES
    ('concentration_clear_days',
     'D59 Z15 引用人工放行结论的有效天数（方案写 30 天；月度对账单相隔 30～31 天、复核要几天，30 天会让相邻两期刚好错过，取 35 天；老板 2026-11-17 确认，D65）'),
    ('concentration_clear_single_ppm',
     'D59 Z15 自动放行的本笔金额不超过原放行金额的倍数（ppm，1,500,000 = 1.5 倍；老板 2026-11-17 确认，D65）'),
    ('concentration_clear_total_ppm',
     'D59 Z15 引用同一结论自动放行的累计金额不超过原放行金额的倍数（ppm，3,000,000 = 3 倍；老板 2026-11-17 确认，D65）')
  ) AS d(key, description)
 WHERE s.key = d.key;
