// 出站代理状态颜色。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { egressTone } from '../src/views/admin/Overview/egress.ts'

const s = (egress: { proxy_configured: boolean; instances?: number; instances_healthy?: number }, healthy = true) => ({ egress, egress_proxy_healthy: healthy })

test('未配置代理为灰', () => {
  assert.equal(egressTone(s({ proxy_configured: false }, false)), 'gray')
})

test('按实例数：全部正常绿、部分正常橙、都不正常红', () => {
  assert.equal(egressTone(s({ proxy_configured: true, instances: 3, instances_healthy: 3 })), 'green')
  assert.equal(egressTone(s({ proxy_configured: true, instances: 3, instances_healthy: 1 })), 'orange')
  assert.equal(egressTone(s({ proxy_configured: true, instances: 3, instances_healthy: 0 })), 'red')
  assert.equal(egressTone(s({ proxy_configured: true, instances: 3 })), 'red')
  // 健康检查不通（0 个实例）即使旧字段说正常也是红
  assert.equal(egressTone(s({ proxy_configured: true, instances: 0, instances_healthy: 0 }, true)), 'red')
})

test('旧后端没有实例数：按 egress_proxy_healthy', () => {
  assert.equal(egressTone(s({ proxy_configured: true }, true)), 'green')
  assert.equal(egressTone(s({ proxy_configured: true }, false)), 'red')
})
