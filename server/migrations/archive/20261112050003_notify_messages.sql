-- notify 模块：站内信跳转与去重、公告发布时间（03 5.8；02 附 A；04 P16 消息中心、P24「公告与协议」）。
--
-- messages.target：点击跳转的前端路由（如 /sell/listings/lst_xxx），可空。
-- messages.dedupe_key：调用方给的去重键（如「对账单 stm_x 第 3 天提醒」），同一用户同键只写一条；可空。
-- announcements.published_at / withdrawn_at：实际发布、撤回时间；publish_at 仍是计划展示时间（为空表示发布即展示）。

ALTER TABLE messages
  ADD COLUMN target     TEXT,
  ADD COLUMN dedupe_key TEXT;
CREATE UNIQUE INDEX messages_dedupe_uq ON messages (user_id, dedupe_key) WHERE dedupe_key IS NOT NULL;

ALTER TABLE announcements
  ADD COLUMN published_at TIMESTAMPTZ,
  ADD COLUMN withdrawn_at TIMESTAMPTZ,
  ADD CONSTRAINT announcements_status_ck CHECK (status IN (1, 2, 3));
CREATE INDEX announcements_status_idx ON announcements (status, publish_at DESC);
