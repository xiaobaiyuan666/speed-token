<script setup lang="ts">
import { SOURCE_URL } from '@/config'
</script>

<template>
  <a v-if="SOURCE_URL" class="st-source" :href="SOURCE_URL" target="_blank" rel="noopener noreferrer">源代码 · AGPL-3.0</a>
</template>

<style scoped>
.st-source { margin-inline: 8px; white-space: nowrap; color: inherit; text-underline-offset: 3px; }
.st-source:hover { text-decoration-thickness: 2px; }
</style>
