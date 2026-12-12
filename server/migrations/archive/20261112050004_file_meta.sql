-- file 模块：上传时的原始文件名（04 P19 材料预览、P15 已传材料列表显示用；只做展示，不参与对象键）。

ALTER TABLE files ADD COLUMN name TEXT NOT NULL DEFAULT '' CHECK (char_length(name) <= 200);
