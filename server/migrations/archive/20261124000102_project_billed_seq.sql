-- 项目预算预警的变化信号（00 A393 修正）。
--
-- project_budget_scans 原来用「项目里当前 Key 的 quota_used 之和」判断项目有没有新用量；但项目花费按 usage_records.project_id
-- （请求时所属项目）求和，Key 移出项目后才入账的记录只累加 Key 的 quota_used，项目的信号不变，预警会漏发。
-- 改为与花费同一口径：入账事务里每写入一条 project_id 非空、buyer_cost > 0 的用量记录，给该项目的 billed_seq 加一；
-- 预警任务比较 billed_seq 与上次扫描时记下的值（project_budget_scans.scanned_used 改存这个序号）。
-- 单独建表而不放在 projects 上：入账高频写这一行，不与项目编辑的 FOR UPDATE、放 Key 进项目的 FOR SHARE 抢锁。
CREATE TABLE project_billed_seq (
  project_id BIGINT PRIMARY KEY REFERENCES projects(id),
  billed_seq BIGINT NOT NULL DEFAULT 0
);
COMMENT ON TABLE project_billed_seq IS '项目已入账用量记录的计数（00 A393），只作项目预算预警的变化信号';
COMMENT ON COLUMN project_budget_scans.scanned_used IS '上次扫描时的 project_billed_seq.billed_seq（00 A393 修正：原为项目内 Key 的 quota_used 之和）';
-- 已有的扫描记录作废，迁移后每个项目都重扫一次
DELETE FROM project_budget_scans;
