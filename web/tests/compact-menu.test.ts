import { test } from 'node:test'
import assert from 'node:assert/strict'
import { buildAdminMenu, compactAdminMenu } from '../src/layouts/admin-menu.ts'

test('折叠菜单保持各角色可用入口，不重复、不遗漏，待办与多人审批常驻', () => {
  for (const role of ['ops', 'finance', 'super'] as const) {
    for (const singleAdmin of [true, false]) {
      for (const enabled of [true, false]) {
        const countFor = (path: string) => path === '/admin/procurement' ? 1 : 0
        const groups = buildAdminMenu({
          hasRole: roles => role === 'super' || !roles?.length || roles.includes(role),
          countFor, singleAdmin, setupPending: enabled, moduleOn: () => enabled,
        })
        const expected = groups.flatMap(group => group.items)
        const { primary, sections } = compactAdminMenu(groups, countFor, singleAdmin)
        const actual = primary.concat(sections.flatMap(group => group.items))
        assert.deepEqual(actual.map(i => i.path).sort(), expected.map(i => i.path).sort())
        assert.ok(sections.every(group => group.items.length > 1))
        assert.ok(primary.some(i => i.path === '/admin/workbench'))
        assert.ok(primary.some(i => i.path === '/admin/procurement'))
        for (const item of expected) {
          if (item.pinMulti && !singleAdmin) assert.ok(primary.includes(item))
        }
      }
    }
  }
})

test('清掉待办后项目回到原来的分组', () => {
  const groups = buildAdminMenu({ hasRole: () => true, countFor: () => 0, setupPending: false })
  const busy = compactAdminMenu(groups, path => path === '/admin/models' ? 3 : 0, true)
  const quiet = compactAdminMenu(groups, () => 0, true)
  assert.ok(busy.primary.some(i => i.path === '/admin/models'))
  assert.ok(quiet.sections.find(g => g.group === '市场管理')?.items.some(i => i.path === '/admin/models'))
})
