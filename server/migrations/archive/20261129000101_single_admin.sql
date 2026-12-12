--
-- （1）系统设置 approval_single_admin（默认 true）：开着时各业务的「发起人 ≠ 复核人 / 审批人」「另一位超管复核」「关联组回避」
--      一律放行，同一名员工可以自己发起、自己复核；复核类系统设置保存即生效（不生成待复核单的两步）。每次放行另写审计
--      approval.single_admin_self（after.single_admin = true）。关掉回到原来的四眼规则。开关本身是普通设置（不需要复核）。
-- （2）四眼规则原来在库里也有一道 CHECK（复核人 <> 发起人）。开关打开时库约束会挡住单人复核，所以这里去掉这些 CHECK，
--      改由应用层按开关判断（platform/approval；开关关着时与原来一样拒绝）。发起人、复核人列都保留，数据结构不变。
--      只删「复核 / 审批 / 裁定人列 <> 发起 / 登记 / 经办 / 出结论人列」形式的约束（按定义匹配，不按自动生成的名字），
--      其他 CHECK（如 disputes 的 buyer_id <> seller_id、status <> … 的状态约束）不动。

SET LOCAL lock_timeout = '5s';

INSERT INTO system_settings (key, value, description) VALUES
  ('approval_single_admin', 'true',
   '00 D77 / A408 单管理员模式：开着时同一名员工可以自己发起、自己复核或审批（不再要求另一位员工 / 超管复核，关联组回避也放行），每次放行写审计；关掉恢复两人复核')
ON CONFLICT (key) DO NOTHING;

DO $$
DECLARE
  r record;
BEGIN
  -- 先按本 schema 过滤（MATERIALIZED），再取约束定义：别的 schema 里正被删的表不会被 pg_get_constraintdef 碰到
  FOR r IN
    WITH mine AS MATERIALIZED (
      SELECT c.oid, c.conrelid, c.conname
        FROM pg_constraint c
        JOIN pg_namespace n ON n.oid = c.connamespace
       WHERE n.nspname = current_schema() AND c.contype = 'c'
    )
    SELECT conrelid::regclass AS tbl, conname
      FROM mine
     WHERE pg_get_constraintdef(oid) ~
           '\((reviewer_id|reviewed_by|approved_by|approver_id|confirm_reviewed_by|second_reviewer_id|reviewer|proposer_id) <> (applicant_id|applicant|created_by|requested_by|registered_by|confirmed_by|reviewer_id|concluded_by|last_requested_by|arbiter_id)\)'
  LOOP
    EXECUTE format('ALTER TABLE %s DROP CONSTRAINT %I', r.tbl, r.conname);
  END LOOP;
END $$;
