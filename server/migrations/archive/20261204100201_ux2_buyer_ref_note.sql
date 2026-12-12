-- 评审 B1 第②步（2026-11-27）：模型目录的参考价出处拆成两个字段。
--   ref_source：对外来源，短标签（例如「DeepSeek 官网」），公开接口与前台悬停提示只用它；不得含网址与待办字样（catalog.validate 校验）。
--   ref_note  ：内部备注，仅管理端可见：取价页地址、取价方式、待核对事项等。
-- 存量数据：原 ref_source 全文整体移入 ref_note；对外来源只在原文能直接取出「××官网……」短语时保留（取第一个网址之前的部分），
-- 其余（引用上游平台、带「核对」「再改」「待」等待办字样、示例数据）一律留空 —— 留空时前台不显示划线参考价，由运营在模型目录补填。
-- 不编造来源：保留的短语一字不改取自原文。
-- 可重复执行：只处理 ref_note 仍为空的行，已拆过或运营已填内部备注的行不动。
-- 加锁照 00 A80（7）：lock_timeout 5 秒；加可空列不重写表。

SET LOCAL lock_timeout = '5s';

ALTER TABLE models_catalog ADD COLUMN IF NOT EXISTS ref_note TEXT;
COMMENT ON COLUMN models_catalog.ref_source IS '参考价对外来源（短标签，最长 40 字，不含网址与待办字样；公开接口下发）';
COMMENT ON COLUMN models_catalog.ref_note IS '参考价内部备注（取价页地址、取价方式、待核对事项；仅管理端可见，评审 B1）';

WITH src AS (
  SELECT model_code, ref_source AS full_text,
         btrim(regexp_replace(ref_source, '\s*(https?://|www\.|[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)*\.(com|cn|ai|io|net|org|dev)).*$', ''), ' 　，,；;：:（(·-') AS head
    FROM models_catalog
   WHERE ref_source IS NOT NULL AND btrim(ref_source) <> ''
     AND ref_note IS NULL  -- 只处理还没拆过的行：重复执行不覆盖已拆出的内部备注与运营后填的内容
)
UPDATE models_catalog mc
   SET ref_note = src.full_text,
       ref_source = CASE
         WHEN src.head LIKE '%官网%'
          AND src.head !~ '(核对|再改|待|TODO|上游平台|示例)'
          AND char_length(src.head) BETWEEN 2 AND 40
         THEN src.head
         ELSE NULL
       END
  FROM src
 WHERE mc.model_code = src.model_code;
