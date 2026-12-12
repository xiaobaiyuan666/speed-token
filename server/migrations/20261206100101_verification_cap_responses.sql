-- 00 D103（2026-11-30）：验真实测「上游原生支持 OpenAI Responses API」。
--   转不成 chat/completions，又没有挂牌标为原生支持，全部 503 no_native_listing。上游平台导入的挂牌（D82）从来不会被标原生。
--   listings.cap_responses 与 cap_tools 等同口径：0 未测、2 实测支持、3 实测不支持。只对 OpenAI 协议的对话挂牌测；
--   网关把实测支持的挂牌与卖家声明（assets.responses_native）、官方直连 OpenAI 一样按原生直通。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；加带常量默认值的列不重写表。
SET LOCAL lock_timeout = '5s';

ALTER TABLE listings ADD COLUMN IF NOT EXISTS cap_responses SMALLINT NOT NULL DEFAULT 0;
ALTER TABLE listings ADD COLUMN IF NOT EXISTS cap_responses_at TIMESTAMPTZ;
COMMENT ON COLUMN listings.cap_responses IS '00 D103 验真实测上游是否原生支持 /v1/responses：0 未测、2 支持、3 不支持（只测 OpenAI 协议对话挂牌）';
COMMENT ON COLUMN listings.cap_responses_at IS '00 D103 cap_responses 最近一次实测时间（没测成不更新）';
