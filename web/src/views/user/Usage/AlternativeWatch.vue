<script setup lang="ts">
import WatchSyncNotice from '../../public/Hall/WatchSyncNotice.vue'
import { useWatchlist } from '../../public/Hall/shared'

const props = defineProps<{ model: string }>()
const { isWatched, toggle, syncing, storageText } = useWatchlist()
function add() {
  if (!syncing.value && !isWatched(props.model)) toggle(props.model)
}
</script>

<template>
  <div class="alt-watch">
    <div>
      <a-button type="primary" size="small" :disabled="syncing || isWatched(model)" @click="add">
        {{ isWatched(model) ? '已加入自选' : '加入自选' }}
      </a-button>
      <router-link :to="{ name: 'model-detail', params: { modelCode: model } }">查看模型行情</router-link>
    </div>
    <small>{{ storageText }}</small>
    <WatchSyncNotice />
  </div>
</template>

<style scoped>
.alt-watch { text-align: center; }
.alt-watch a { margin-left: 14px; color: var(--st-primary); }
.alt-watch small { margin: 10px 0; color: var(--st-text-2); }
</style>
