-- 平台自动化第三批「财务」审查修正（00 A277）。
--
-- （1）已下载的代发批次作废要两个人：第一人提出作废（cancel_requested_*），另一名财务或超管确认后才作废；
--      没下载过、或批次里的单子都已登记付款 / 失败的，一人即可作废。作废时还在批次里的单子记 canceled_after_download，
--      重新导出要勾「已在网银核对没付过」；登记付款失败后清掉。
-- （2）bank_import_rows.blocks_manual：回单里收款账号全号或户名与记录不符的行（state=3）为 true，
--      这张单子在原页面也不能登记已付 / 复核通过，直到登记付款失败或超管核实后标「不处理」。
--      「收款账户在申请后改过、核对不了全号」的 state=3 行为 false（仍允许人工在原页面登记）。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；加的列不带易变默认。

SET LOCAL lock_timeout = '5s';

ALTER TABLE bank_export_batches
  ADD COLUMN cancel_requested_by     BIGINT REFERENCES staff(id),
  ADD COLUMN cancel_requested_at     TIMESTAMPTZ,
  ADD COLUMN cancel_request_reason   TEXT;
COMMENT ON COLUMN bank_export_batches.cancel_requested_by IS 'D59 A277（2） 已下载批次的作废申请人；另一名财务或超管确认后才作废（防已交网银的批次被作废重导、同一笔付两次）';

ALTER TABLE bank_export_items
  ADD COLUMN canceled_after_download BOOLEAN NOT NULL DEFAULT false;
COMMENT ON COLUMN bank_export_items.canceled_after_download IS 'D59 A277（2） 这一笔所在批次下载后被作废：重新导出前要财务确认已在网银核对没付过；登记付款失败后清掉';

ALTER TABLE bank_import_rows
  ADD COLUMN blocks_manual BOOLEAN NOT NULL DEFAULT false;
COMMENT ON COLUMN bank_import_rows.blocks_manual IS 'D59 A277（3） 回单收款账号全号或户名与记录不符：这张单子在原页面也不能登记已付，直到登记付款失败或超管核实后标不处理';
CREATE INDEX bank_import_rows_block_idx ON bank_import_rows (ref_type, ref_id) WHERE state = 3 AND blocks_manual;
