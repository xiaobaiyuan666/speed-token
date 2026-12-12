// 管理端用户管理、系统设置、结算申请列表
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { join, dirname } from 'node:path'
import { fileURLToPath } from 'node:url'

const repo = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (p: string) => readFileSync(join(repo, p), 'utf8')

test('用户列表：账号状态紧跟用户列，注册时间改为日期（悬停看完整时间）', () => {
  const s = read('src/views/admin/Users/UsersTab.vue')
  const cols = [...s.matchAll(/<a-table-column title="([^"]+)"/g)].map((m) => m[1])
  assert.deepEqual(cols.slice(0, 3), ['用户', '状态', '实名'])
  assert.match(s, /title="注册日期" :width="110"/)
})

test('用户详情：超管可协助更换手机号（新号 + 原因），用户全部登录失效', () => {
  const s = read('src/views/admin/Users/UserDrawer.vue')
  assert.match(s, /v-if="isSuper && u\.status !== 'closed'" class="ud-phone" @click="openPhone">更换</)
  assert.match(s, /changeUserPhone\(u\.value\.id, \{ phone, reason: phoneForm\.value\.reason\.trim\(\) \}/)
  assert.match(s, /请先核对本人身份/)
  assert.match(read('src/api/admin/users.ts'), /p`\/admin\/users\/\$\{id\}\/phone`/)
})
