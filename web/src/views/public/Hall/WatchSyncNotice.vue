<script setup lang="ts">
import { retryWatchSync, watchSyncFailed } from './shared'
</script>

<template>
  <a-alert v-if="watchSyncFailed" type="warning">
    自选同步失败，站内信仍按账号中已同步的列表发送。
    <template #action><a-button size="mini" @click="retryWatchSync">重新同步</a-button></template>
  </a-alert>
</template>
