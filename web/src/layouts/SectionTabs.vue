<script setup lang="ts">
/* 分栏与侧栏高亮共用菜单映射，按当前卖家身份和权限过滤。 */
import { computed } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useSessionStore } from '@/stores/session'
import { useSellerTodosStore } from '@/stores/seller-todos'
import { sectionOf, tabVisible, type SectionTab } from './sections'
import { isSelfOperated } from '@/utils/self-operated'

const route = useRoute()
const router = useRouter()
const session = useSessionStore()
const sellerTodos = useSellerTodosStore()

const current = computed(() => sectionOf(route.path, !!sellerTodos.data?.is_supplier, route.query))

const visible = computed(() => {
  const c = current.value
  // 两个同级列表在标题行互相跳转，导入、编辑和详情页仍保留分栏。
  if (!c || route.path === '/sell/listings' || route.path === '/sell/platforms') return []
  const isSupplier = !!sellerTodos.data?.is_supplier
  const ctx = { isSupplier, hasCases: sellerTodos.hasCases, kycLevel: session.kycLevel, selfOperated: isSelfOperated(session.account) }
  return c.section.tabs.filter((t) => t === c.tab || tabVisible(t, ctx))
})

const disabled = (t: SectionTab) => !!t.sellGated && !session.sellAccess
const badge = (t: SectionTab) =>
  t.badge === 'disputes' ? sellerTodos.data?.disputes_to_reply ?? 0 : t.badge === 'cases' ? sellerTodos.casesToAppeal() : 0

function go(t: SectionTab) {
  if (disabled(t) || t === current.value?.tab) return
  router.push(t.query ? { path: t.path, query: t.query } : t.path)
}
</script>

<template>
  <nav v-if="visible.length > 1" class="st-section-tabs" aria-label="本栏目页面">
    <template v-for="t in visible" :key="t.title">
      <a-tooltip v-if="disabled(t)" content="开通卖出后可用">
        <span class="st-section-tabs__item is-disabled">{{ t.title }}</span>
      </a-tooltip>
      <a
        v-else
        href="#"
        class="st-section-tabs__item"
        :class="{ 'is-active': t === current?.tab }"
        :aria-current="t === current?.tab ? 'page' : undefined"
        @click.prevent="go(t)"
      >
        {{ t.title }}<span v-if="badge(t)" class="st-section-tabs__badge">{{ badge(t) }}</span>
      </a>
    </template>
  </nav>
</template>

<style scoped>
.st-section-tabs {
  display: flex; gap: 4px; flex-wrap: wrap; margin: 16px 0 0; padding: 4px;
  background: var(--st-fill-1, #F7F8FA); border-radius: 8px; width: fit-content; max-width: 100%;
}
.st-section-tabs__item {
  display: inline-flex; align-items: center; gap: 6px; padding: 6px 14px; border-radius: 6px;
  font-size: 13px; color: var(--st-text-2); text-decoration: none; white-space: nowrap;
}
.st-section-tabs__item:hover { color: var(--st-text-1); }
.st-section-tabs__item.is-active { background: #fff; color: var(--st-primary); font-weight: 500; box-shadow: 0 1px 2px rgba(0, 0, 0, 0.06); }
.st-section-tabs__item.is-disabled { color: var(--st-text-4); cursor: not-allowed; }
.st-section-tabs__badge {
  min-width: 16px; height: 16px; padding: 0 4px; border-radius: 8px; background: var(--st-danger); color: #fff;
  font-size: 11px; line-height: 16px; text-align: center;
}
</style>
