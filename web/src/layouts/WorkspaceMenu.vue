<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { IconApps } from '@arco-design/web-vue/es/icon'
import { useSessionStore } from '@/stores/session'
import { useSellerTodosStore } from '@/stores/seller-todos'
import { BUYER_MENU, SELLER_MENU, type MenuItem } from './menus'

const props = defineProps<{ seller: boolean; selectedKeys: string[]; collapsed?: boolean }>()
const emit = defineEmits<{ select: [path: string] }>()
const session = useSessionStore()
const route = useRoute()
const todos = useSellerTodosStore()
const [common, tools] = BUYER_MENU
const items = computed(() => {
  if (!props.seller) return common.items
  return SELLER_MENU.filter(item =>
    (!item.supplier || (item.supplier === 'only') === !!todos.data?.is_supplier) &&
    (!item.onlyWith || todos.hasCases || route.path === item.path),
  )
})
const disabled = (item: MenuItem) => item.sellGated && !session.sellAccess
const disputes = computed(() => (todos.data?.disputes_to_reply ?? 0) + todos.casesToAppeal())
const openKeys = ref<string[]>([])
watch(() => props.selectedKeys[0], path => {
  if (tools.items.some(item => item.path === path)) openKeys.value = ['tools']
}, { immediate: true })
</script>

<template>
  <a-menu v-model:open-keys="openKeys" class="st-menu" :selected-keys="selectedKeys" :collapsed="collapsed"
    :collapsed-width="64" @menu-item-click="(key: string) => emit('select', key)">
    <a-menu-item v-for="item in items" :key="item.path" :disabled="disabled(item)">
      <template #icon><component :is="item.icon" /></template>
      <a-tooltip v-if="disabled(item)" content="开通卖出后可用" position="right"><span>{{ item.title }}</span></a-tooltip>
      <template v-else>
        {{ item.title }}<span v-if="item.badge === 'all-disputes' && disputes" class="st-menu__badge">{{ disputes }}</span>
      </template>
    </a-menu-item>
    <a-sub-menu v-if="!seller" key="tools" :title="tools.group">
      <template #icon><IconApps /></template>
      <a-menu-item v-for="item in tools.items" :key="item.path">
        <template #icon><component :is="item.icon" /></template>
        {{ item.title }}
      </a-menu-item>
    </a-sub-menu>
  </a-menu>
</template>

<style scoped>
.st-menu__badge { margin-left: 6px; min-width: 16px; padding: 0 5px; border-radius: 8px; background: var(--st-danger, #f53f3f); color: #fff; font-size: 11px; line-height: 16px; display: inline-block; text-align: center; }
</style>
