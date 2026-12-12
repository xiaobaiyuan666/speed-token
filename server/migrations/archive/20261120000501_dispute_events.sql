-- 00 A389（方案-1a收尾 P08-1）：dispute_events —— 争议时间线事件。
-- 以前买家 / 卖家 / 管理端抽屉的时间线全靠 disputes 的字段推导，初筛时间、转卖家时间推不出来，多次动作（补充材料、卖家同意退款后买家表态、
-- 复核）的先后也只能猜。之后每个动作在同一事务里写一条事件，详情按时间先后返回（admin_only 的只给管理端）。
--
-- kind：created 买家发起 / triage_manual 系统初筛转人工（只给管理端）/ forwarded 转卖家回应 / auto_refund 系统自动退款 / auto_reject 系统自动驳回 /
--       retest_started 加跑指纹抽检（只给管理端）/ buyer_supplement 买家补充材料 / seller_replied 卖家回应 / seller_agreed 卖家同意退款 /
--       offer_accepted、offer_contested、offer_deemed 买家对卖家部分退款表态（接受 / 不接受 / 期限内未表态视为接受）/
--       reply_timeout 卖家回应期届满 / decided 运营裁决 / withdrawn 买家撤回 / appeal_requested 申请复核 / appeal_decided 超管复核 /
--       escalated 裁决超期升级（只给管理端）
-- actor：buyer / seller / staff / system；actor_id 只在 staff 时填（后台账号 ID，只给管理端看）。
-- files：这一步提交的材料对象键（发起、补充、卖家回应），前端按键对上 buyer_materials / seller_materials 显示文件名与预览。
-- status：这一步之后的争议状态（同 disputes.status）；回填时推不准的留空。
-- time_approx：回填时没有准确时间、按其他字段推算的（界面写「约」）。
--
-- 回填：迁移前的争议按 disputes 上已有的时间戳补事件（每笔只补一次：已有事件的不补）。disputes 不是热表，量小，一次插完。
SET LOCAL lock_timeout = '5s';

CREATE TABLE dispute_events (
  id          BIGSERIAL PRIMARY KEY,
  dispute_id  BIGINT NOT NULL REFERENCES disputes(id),
  kind        TEXT NOT NULL,
  actor       TEXT NOT NULL CHECK (actor IN ('buyer', 'seller', 'staff', 'system')),
  actor_id    BIGINT,
  status      SMALLINT,
  note        TEXT,
  files       TEXT[] NOT NULL DEFAULT '{}',
  admin_only  BOOLEAN NOT NULL DEFAULT false,
  time_approx BOOLEAN NOT NULL DEFAULT false,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX dispute_events_dispute_idx ON dispute_events (dispute_id, created_at, id);
COMMENT ON TABLE dispute_events IS '00 A389 争议时间线事件（每个动作一条，同一事务写入；admin_only 的只给管理端）';

-- ---- 回填（按动作的先后顺序插，同一时刻的按插入顺序排）----
CREATE TEMP TABLE _de_todo ON COMMIT DROP AS
  SELECT d.* FROM disputes d WHERE NOT EXISTS (SELECT 1 FROM dispute_events e WHERE e.dispute_id = d.id);

-- 发起：发起时的文件 = 全部买家文件 − 后来补充的
INSERT INTO dispute_events (dispute_id, kind, actor, status, note, files, created_at)
SELECT d.id, 'created', 'buyer', 1,
       CASE WHEN d.resubmit_of IS NOT NULL THEN '对被系统自动驳回的争议补证据重提' END,
       COALESCE(ARRAY(SELECT k FROM unnest(d.buyer_evidence_keys) k
                      WHERE k NOT IN (SELECT jsonb_array_elements_text(s->'evidence_keys') FROM jsonb_array_elements(d.buyer_supplements) s)), '{}'),
       d.created_at
FROM _de_todo d;

-- 系统初筛转人工（只给管理端）
INSERT INTO dispute_events (dispute_id, kind, actor, note, admin_only, created_at)
SELECT d.id, 'triage_manual', 'system',
       NULLIF((SELECT string_agg(x, '；') FROM jsonb_array_elements_text(COALESCE(d.auto_triage->'manual_reasons', '[]'::jsonb)) x), ''),
       true, d.created_at
FROM _de_todo d WHERE d.auto_triage->>'action' = 'manual';

-- 转卖家回应：系统自动转的就是发起时刻；运营转的没有记时间，按回应期限倒推 48 小时（标「约」）
INSERT INTO dispute_events (dispute_id, kind, actor, status, note, time_approx, created_at)
SELECT d.id, 'forwarded', CASE WHEN d.auto_triage->>'action' = 'forward' THEN 'system' ELSE 'staff' END, 2,
       '回应期限 ' || to_char(d.seller_reply_deadline AT TIME ZONE 'Asia/Shanghai', 'YYYY-MM-DD HH24:MI'),
       d.auto_triage->>'action' IS DISTINCT FROM 'forward',
       CASE WHEN d.auto_triage->>'action' = 'forward' THEN d.created_at ELSE d.seller_reply_deadline - interval '48 hours' END
FROM _de_todo d WHERE d.seller_reply_deadline IS NOT NULL;

-- 买家补充材料
INSERT INTO dispute_events (dispute_id, kind, actor, note, files, created_at)
SELECT d.id, 'buyer_supplement', 'buyer', NULLIF(s->>'note', ''),
       COALESCE(ARRAY(SELECT jsonb_array_elements_text(COALESCE(s->'evidence_keys', '[]'::jsonb))), '{}'),
       (s->>'at')::timestamptz
FROM _de_todo d, jsonb_array_elements(d.buyer_supplements) WITH ORDINALITY AS t(s, n)
WHERE s ? 'at'
ORDER BY d.id, n;

-- 卖家回应（A154 之前回应的没有回应时间：按裁决时间或最后更新时间，标「约」）
INSERT INTO dispute_events (dispute_id, kind, actor, status, note, files, time_approx, created_at)
SELECT d.id, 'seller_replied', 'seller', 3, d.seller_reply, d.seller_evidence_keys, d.seller_replied_at IS NULL,
       COALESCE(d.seller_replied_at, d.decided_at, d.updated_at)
FROM _de_todo d WHERE d.seller_reply IS NOT NULL;

-- 卖家同意退款（D55 Z22）
INSERT INTO dispute_events (dispute_id, kind, actor, note, created_at)
SELECT d.id, 'seller_agreed', 'seller',
       CASE WHEN d.seller_offer->>'kind' = 'full' THEN '同意全额退款' ELSE '同意部分退款' END
         || ' ¥' || to_char((d.seller_offer->>'amount_micros')::bigint / 1000000.0, 'FM999999999990.00')
         || COALESCE('（' || (d.seller_offer->>'manual_reason') || '）', ''),
       (d.seller_offer->>'at')::timestamptz
FROM _de_todo d WHERE d.seller_offer IS NOT NULL AND d.seller_offer ? 'at';

INSERT INTO dispute_events (dispute_id, kind, actor, note, created_at)
SELECT d.id, CASE d.seller_offer->>'buyer_response' WHEN 'accept' THEN 'offer_accepted' WHEN 'contest' THEN 'offer_contested' ELSE 'offer_deemed' END,
       CASE WHEN d.seller_offer->>'buyer_response' = 'deemed' THEN 'system' ELSE 'buyer' END, NULL,
       (d.seller_offer->>'responded_at')::timestamptz
FROM _de_todo d WHERE d.seller_offer ? 'responded_at' AND d.seller_offer->>'buyer_response' IN ('accept', 'contest', 'deemed');

-- 卖家回应期届满
INSERT INTO dispute_events (dispute_id, kind, actor, status, created_at)
SELECT d.id, 'reply_timeout', 'system', 3, (d.platform_evidence->>'reply_deadline_passed_at')::timestamptz
FROM _de_todo d WHERE d.platform_evidence ? 'reply_deadline_passed_at';

-- 结案：系统自动 / 运营裁决（卖家同意结案的已由上面两类事件表达，不另记）。复核改过结果的，裁决时的状态推不准，留空
INSERT INTO dispute_events (dispute_id, kind, actor, actor_id, status, note, created_at)
SELECT d.id,
       CASE d.auto_rule WHEN 'dispute.auto_refund' THEN 'auto_refund' WHEN 'dispute.auto_reject' THEN 'auto_reject' ELSE 'decided' END,
       CASE WHEN d.auto_rule IS NOT NULL THEN 'system' ELSE 'staff' END, d.arbiter_id,
       CASE WHEN d.appeal_decided_at IS NULL THEN d.status END, d.decision_basis, d.decided_at
FROM _de_todo d WHERE d.decided_at IS NOT NULL AND (d.auto_rule IS NOT NULL OR d.arbiter_id IS NOT NULL);

-- 撤回
INSERT INTO dispute_events (dispute_id, kind, actor, status, created_at)
SELECT d.id, 'withdrawn', 'buyer', 7, d.buyer_withdrawn_at FROM _de_todo d WHERE d.buyer_withdrawn_at IS NOT NULL;

-- 申请复核
INSERT INTO dispute_events (dispute_id, kind, actor, note, created_at)
SELECT d.id, 'appeal_requested', 'buyer', d.buyer_appeal->>'reason', (d.buyer_appeal->>'at')::timestamptz
FROM _de_todo d WHERE d.buyer_appeal IS NOT NULL AND d.buyer_appeal ? 'at';
INSERT INTO dispute_events (dispute_id, kind, actor, note, created_at)
SELECT d.id, 'appeal_requested', 'seller', d.seller_appeal->>'reason', (d.seller_appeal->>'at')::timestamptz
FROM _de_todo d WHERE d.seller_appeal IS NOT NULL AND d.seller_appeal ? 'at';

-- 超管复核
INSERT INTO dispute_events (dispute_id, kind, actor, actor_id, status, note, created_at)
SELECT d.id, 'appeal_decided', 'staff', d.appeal_arbiter_id, d.status, d.appeal_decision, d.appeal_decided_at
FROM _de_todo d WHERE d.appeal_decided_at IS NOT NULL;

-- 裁决超期升级（只给管理端）
INSERT INTO dispute_events (dispute_id, kind, actor, admin_only, created_at)
SELECT d.id, 'escalated', 'system', true, d.escalated_at FROM _de_todo d WHERE d.escalated_at IS NOT NULL;
