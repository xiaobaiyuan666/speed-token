// 下载文件名解析（对账单明细 CSV 按服务端 Content-Disposition 命名）。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { filenameFromDisposition } from '../src/utils/content-disposition.ts'

const FB = 'fallback.csv'

test('没有头或没有文件名用 fallback', () => {
  assert.equal(filenameFromDisposition(null, FB), FB)
  assert.equal(filenameFromDisposition('', FB), FB)
  assert.equal(filenameFromDisposition('attachment', FB), FB)
  assert.equal(filenameFromDisposition('attachment; filename=""', FB), FB)
})

test('filename* 优先（RFC 5987，UTF-8 百分号编码）', () => {
  const zh = encodeURIComponent('ST202611-明细.csv')
  assert.equal(filenameFromDisposition(`attachment; filename="statement.csv"; filename*=UTF-8''${zh}`, FB), 'ST202611-明细.csv')
  assert.equal(filenameFromDisposition(`attachment; filename*=utf-8'zh-CN'${zh}`, FB), 'ST202611-明细.csv')
  assert.equal(filenameFromDisposition(`attachment; filename*=ISO-8859-1''caf%E9.csv`, FB), 'café.csv')
})

test('filename* 解不开时退回 filename', () => {
  assert.equal(filenameFromDisposition(`attachment; filename*=UTF-8''%E6%ZZ; filename="ok.csv"`, FB), 'ok.csv')
  assert.equal(filenameFromDisposition(`attachment; filename*=GBK''abc; filename=ok.csv`, FB), 'ok.csv')
})

test('filename 带引号与转义、不带引号', () => {
  assert.equal(filenameFromDisposition('attachment; filename="a \\"b\\".csv"', FB), 'a "b".csv')
  assert.equal(filenameFromDisposition('attachment; filename=plain.csv', FB), 'plain.csv')
  assert.equal(filenameFromDisposition('attachment;filename=plain.csv;size=10', FB), 'plain.csv')
})

test('去掉路径分隔符', () => {
  assert.equal(filenameFromDisposition('attachment; filename="../../etc/x.csv"', FB), 'x.csv')
  assert.equal(filenameFromDisposition('attachment; filename="dir\\\\"', FB), FB)
})
