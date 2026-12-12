<script setup lang="ts">
withDefaults(defineProps<{ admin?: boolean; to?: string }>(), { admin: false, to: '/hall' })
</script>

<template>
  <router-link :to="to" class="st-brand" :aria-label="admin ? 'SpeedToken 管理端' : 'SpeedToken'">
    <img class="st-brand__logo" src="/favicon.svg" width="28" height="28" alt="" />
    <span class="st-brand__name">SpeedToken</span>
    <span v-if="admin" class="st-brand__admin">管理端</span>
  </router-link>
</template>

<style scoped>
.st-brand {
  display: inline-flex;
  align-items: center;
  gap: 9px;
  flex-shrink: 0;
  color: white;
  font-size: var(--st-brand-size, 22px);
  line-height: 1.2;
  font-weight: 600;
  text-decoration: none;
  white-space: nowrap;
}
.st-brand__logo { width: 1.3em; height: 1.3em; }
.st-brand__admin { font-weight: 400; }
@media (max-width: 767px) {
  .st-brand { font-size: var(--st-brand-size, 17px); gap: 7px; }
}
</style>
