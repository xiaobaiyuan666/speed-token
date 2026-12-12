// 卖家日常：改价、挂牌列表、质量与等级、经营分析；账号：更换手机号
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { join, dirname } from 'node:path'
import { fileURLToPath } from 'node:url'

const repo = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (p: string) => readFileSync(join(repo, p), 'utf8')

test('我的挂牌：子表「操作」列固定在右侧并有底色（1280 宽时暂停 / 改价 / 自测不在屏幕外）', () => {
  const s = read('src/views/user/MyListings.vue')
  assert.match(s, /<a-table-column title="操作" :width="160" fixed="right">/)
  assert.match(s, /\.ml__subtable\.arco-table :deep\(\.arco-table-td\.arco-table-col-fixed-right\)/)
})

test('改价：缓存价跟随输入价按比例调整、缓存读取不高于输入价，手动改过的不动；缓存读取高于输入价时提醒', () => {
  const s = read('src/views/user/AssetDetail/PriceChangeForm.vue')
  assert.match(s, /watch\(\(\) => form\.in, followCache\)/)
  assert.match(s, /if \(!cacheTouched\.cr\) form\.cr = mpmToYuan\(Math\.min\(scale\(c\.price_cache_read_micros_per_m\), p\)\)/)
  assert.match(s, /@input="cacheTouched\.cr = true"/)
  assert.match(s, /缓存读取价高于输入价，买家命中缓存反而更贵/)
})

test('质量报告：24h 成功率、首字延迟紧跟挂牌列，样本数并入成功率下方', () => {
  const s = read('src/views/user/Quality/OverviewTab.vue')
  const cols = [...s.matchAll(/<a-table-column (?:title="([^"]+)"|align="right" :width="\d+"|:width="\d+")/g)].map((m) => m[1] ?? '').slice(0, 3)
  assert.deepEqual(cols, ['挂牌', '24h 成功率', '24h 首字延迟（P50）'])
  assert.doesNotMatch(s, /title="24h 样本"/)
  assert.match(s, /样本 \{\{ formatNumber\(m\(record, '24h'\)\?\.sample_n \?\? 0\) \}\}/)
})

test('我的等级：计次类指标写「再有 N 次将命中观察线」；有成交的买家数按「位买家」', async () => {
  const t = read('src/utils/trust.ts')
  assert.match(t, /再有 \$\{int\(c\.watch_margin \+ 1\)\} 次将命中观察线/)
  assert.match(t, /case 'buyers':\n\s+return `\$\{int\(v\)\} 位买家`/)
  assert.match(read('src/views/user/SellerGrade.vue'), /c\.key === 'buyers'\s+\? \{ \.\.\.c, unit: 'buyers'/)
})

test('经营分析：首字延迟没有数据时只写「—」，不带「毫秒」', () => {
  const s = read('src/views/user/SellerAnalytics.vue')
  assert.doesNotMatch(s, /\?\? '—' \}\} 毫秒/)
  assert.match(s, /function ms\(v: number \| null \| undefined\): string/)
})

test('账号：手机号可更换（新号验证码 + 登录密码；没设密码先引导设密码）', () => {
  const p = read('src/views/user/Account/ProfileTab.vue')
  assert.doesNotMatch(p, /暂不支持更换/)
  assert.match(p, /<a class="pf__act" @click="phoneVisible = true">更换<\/a>/)
  const m = read('src/views/user/Account/PhoneChangeModal.vue')
  assert.match(m, /sendPhoneChangeCode\(normPhone\(form\.phone\)/)
  assert.match(m, /changePhone\(\{ new_phone: normPhone\(form\.phone\), code: form\.code\.trim\(\), password: form\.password \}/)
  assert.match(m, /去设置登录密码/)
  const api = read('src/api/console/account.ts')
  assert.match(api, /'\/console\/account\/phone\/code'/)
  assert.match(api, /'\/console\/account\/phone'/)
})
