<script setup lang="ts">
import { computed, ref, watch, type Component } from 'vue'
import { useAdminTodosStore } from '@/stores/admin-todos'
import { MORE_GROUP, type compactAdminMenu } from '../admin-menu'

const props = defineProps<{
  menu: ReturnType<typeof compactAdminMenu>
  icons: Record<string, Component>
  selectedKeys: string[]
  collapsed?: boolean
}>()
const emit = defineEmits<{ select: [path: string] }>()
const store = useAdminTodosStore()
const openKeys = ref<string[]>([])
const activeGroup = computed(() =>
  props.menu.sections.find(g => g.items.some(item => item.path === props.selectedKeys[0]))?.group,
)
watch(activeGroup, group => {
  if (group && !openKeys.value.includes(group)) openKeys.value.push(group)
}, { immediate: true })
</script>

<template>
  <a-menu v-model:open-keys="openKeys" class="st-menu" :selected-keys="selectedKeys" :collapsed="collapsed"
    :collapsed-width="64" @menu-item-click="(path: string) => emit('select', path)">
    <a-menu-item v-for="item in menu.primary" :key="item.path">
      <template #icon><component :is="icons[item.icon]" /></template>
      <span class="st-menu__title">{{ item.title }}</span>
      <span v-if="store.countFor(item.path)" class="st-menu__count" :class="{ 'is-overdue': store.overdueFor(item.path) }">{{ store.countFor(item.path) > 99 ? '99+' : store.countFor(item.path) }}</span>
    </a-menu-item>
    <a-sub-menu v-for="group in menu.sections" :key="group.group" :title="group.group">
      <template #icon>
        <icon-more v-if="group.group === MORE_GROUP" />
        <component :is="icons[group.items[0].icon]" v-else />
      </template>
      <a-menu-item v-for="item in group.items" :key="item.path">{{ item.title }}</a-menu-item>
    </a-sub-menu>
  </a-menu>
</template>

<style scoped>
.st-menu__title { flex: 1; }
.st-menu__count { float: right; min-width: 18px; padding: 0 5px; border-radius: 9px; background: var(--st-bg-page); color: var(--st-text-2); font-size: 12px; line-height: 18px; text-align: center; }
.st-menu__count.is-overdue { background: var(--st-danger, #f53f3f); color: #fff; }
.is-collapsed .st-menu__count { display: none; }
</style>
