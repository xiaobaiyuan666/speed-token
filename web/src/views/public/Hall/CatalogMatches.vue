<script setup lang="ts">
import { ref, watch } from 'vue'
import { IconStar, IconStarFill } from '@arco-design/web-vue/es/icon'
import type { CatalogMatch } from './catalog'

const props = defineProps<{
  matches: CatalogMatch[]
  saved: string[]
  watchOnly: boolean
  directoryAvailable: boolean
  storageText: string
  keyword: string
}>()
defineEmits<{ toggle: [code: string]; showWatch: [] }>()

const pageSize = 6
const limit = ref(pageSize)
watch(() => [props.keyword, props.watchOnly], () => { limit.value = pageSize })
</script>

<template>
  <section class="catalog">
    <div class="catalog__head">
      <strong>{{ watchOnly ? '自选' : '模型目录' }} · 暂无在售行情 ({{ matches.length }})</strong>
      <a-link v-if="!watchOnly && saved.length" @click="$emit('showWatch')">查看自选</a-link>
    </div>
    <p class="catalog__note">{{ storageText }}</p>
    <div v-for="{ code, model } in matches.slice(0, limit)" :key="code" class="catalog__row">
      <router-link v-if="model" :to="{ path: `/hall/${encodeURIComponent(code)}`, query: { pick: '1' } }" class="catalog__model">
        <strong>{{ code }} <icon-right /></strong>
        <span>{{ model.vendor }}<template v-if="model.display_name && model.display_name !== code"> · {{ model.display_name }}</template></span>
      </router-link>
      <div v-else class="catalog__model">
        <strong>{{ code }}</strong>
        <span>{{ directoryAvailable ? '已不在公开目录' : '目录暂不可用' }}</span>
      </div>
      <a-button size="small" :aria-pressed="saved.includes(code)" @click="$emit('toggle', code)">
        <template #icon><IconStarFill v-if="saved.includes(code)" class="catalog__star" /><IconStar v-else /></template>
        {{ saved.includes(code) ? '取消自选' : '加入自选' }}
      </a-button>
    </div>
    <a-link v-if="limit < matches.length" @click="limit += pageSize">显示更多（剩余 {{ matches.length - limit }} 个）</a-link>
  </section>
</template>

<style scoped>
.catalog { margin-top: 16px; font-size: 14px; color: var(--st-text-1); }
.catalog__head, .catalog__row { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 8px; }
.catalog__note, .catalog__model span { color: var(--st-text-3); font-size: 12px; }
.catalog__note { margin: 6px 0 12px; }
.catalog__row { border-top: 1px solid var(--st-table-line); padding: 12px 0; }
.catalog__model { display: flex; flex: 1; min-width: 0; flex-direction: column; gap: 4px; color: inherit; text-decoration: none; overflow-wrap: anywhere; }
a.catalog__model strong { color: var(--st-primary-active); }
a.catalog__model:hover strong, a.catalog__model:focus-visible strong { text-decoration: underline; }
.catalog__star { color: var(--st-warning); }
</style>
