-- 平台自动化第二批「统一待办与审批」（00 D54、A160～A166；方案-自动化与体验优化 T-O1、T-A1、T-O4、T-O5、T-O6、T-A3）。
--
-- （1）staff_notifications：员工通知中心（T-O5，铃铛 + 列表）。由任务 report.staff_notify 每分钟按待办生成，
--      四类：new_todo 有新待办（某类待办从无到有、或最早一单变了）、overdue 待办超期、mismatch 每日核对不平、reviewed 你发起的单被复核。
--      dedupe_key 按员工唯一，同一件事只通知一次（重复生成直接跳过）。只给员工看，不进用户站内信 messages。
-- （2）系统设置 staff_notify_webhook：企业微信 / 钉钉机器人配置位（预留）。kind 取 wecom / dingtalk / 空，url 为空表示不推送；
--      本期不对外发请求（不接外部服务），配置后只写日志「将推送到 …」，接入真实机器人时再放开（00 A164）。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；新表没有外部引用，不涉及大表改动。

SET LOCAL lock_timeout = '5s';

CREATE TABLE staff_notifications (
  id         BIGINT PRIMARY KEY,
  staff_id   BIGINT NOT NULL REFERENCES staff(id),
  kind       TEXT NOT NULL CHECK (kind IN ('new_todo', 'overdue', 'mismatch', 'reviewed')),
  title      TEXT NOT NULL,
  body       TEXT NOT NULL DEFAULT '',
  target     TEXT,                          -- 点开跳到的管理端页面（同待办的 target）
  dedupe_key TEXT NOT NULL,
  read_at    TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (staff_id, dedupe_key)
);
CREATE INDEX staff_notifications_unread ON staff_notifications (staff_id, created_at DESC) WHERE read_at IS NULL;
CREATE INDEX staff_notifications_list ON staff_notifications (staff_id, created_at DESC);
COMMENT ON TABLE staff_notifications IS 'D54 T-O5 员工通知中心：新待办、超期、核对不平、你发起的单被复核（任务 report.staff_notify 生成）';

-- staff_todo_marks：上一次看到的每类待办数量（判断「有新待办」用：数量比上次多才通知；第一次见到只记基线、不通知，免得上线时一下子推一堆）。
CREATE TABLE staff_todo_marks (
  staff_id   BIGINT NOT NULL REFERENCES staff(id),
  todo_type  TEXT NOT NULL,
  count      BIGINT NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (staff_id, todo_type)
);

INSERT INTO system_settings (key, value, description) VALUES
  ('staff_notify_webhook', '{"kind": "", "url": ""}', 'D54 T-O5 员工通知同步推送到企业微信 / 钉钉机器人（kind: wecom / dingtalk；url 为空不推送）。预留配置位：本期只写日志、不对外发请求，接入真实机器人前须确认')
ON CONFLICT (key) DO NOTHING;
