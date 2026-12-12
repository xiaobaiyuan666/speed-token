-- 关联账户识别审查修正（00 A116）。
-- （1）account_suspects.status 新增 4 已失效：待确认期间两个账号已因强信号同组，或弱信号得分降到阈值以下，系统自动结案；
--      之后再次满足条件（不同组、得分达到阈值）时重新待确认。新约束 NOT VALID（存量只有 1～3）。
-- （2）account_group_members.joined_at 索引：增量任务按「新并入组的成员」选起点（采购等同步刷新不打剔除标记，由增量任务补打并暂挂）。

SET LOCAL lock_timeout = '5s';

ALTER TABLE account_suspects DROP CONSTRAINT IF EXISTS account_suspects_status_check;
ALTER TABLE account_suspects ADD CONSTRAINT account_suspects_status_check CHECK (status IN (1, 2, 3, 4)) NOT VALID;
COMMENT ON COLUMN account_suspects.status IS '1 待确认 2 已确认（并组）3 已驳回（含确认后被撤销）4 已失效（系统自动）';

CREATE INDEX IF NOT EXISTS account_group_members_joined_idx ON account_group_members (joined_at);
