<script setup lang="ts">
/** 使用后台下发的披露原文，收起后仍可通过隐私图标查看。 */
import { computed, ref } from 'vue'
import { IconExclamationCircle } from '@arco-design/web-vue/es/icon'
import { usePrivacyNotice } from './shared'
import { useIsMobile } from '@/composables/viewport'
import { NO_OFFICIAL_TEXT, useOfficialAvailability } from '@/composables/official'

const props = withDefaults(defineProps<{ fold?: boolean }>(), { fold: false })

const { text, show, collapsed, close, reopen } = usePrivacyNotice()
const expanded = ref(false)
const isMobile = useIsMobile()
/** 手机上默认折叠 */
const fold = computed(() => props.fold || isMobile.value)
const { none: noOfficial } = useOfficialAvailability()
</script>

<template>
  <a-alert v-if="show" type="normal" closable class="pb" :class="{ 'pb--fold': fold }" @close="close">
    <!-- 折叠时正文最多两行、操作另起一行：原来正文 nowrap 加右侧操作区，窄屏下正文被挤成 0 宽、只剩「展开 · 只用官方直连」 -->
    <template v-if="fold">
      <span class="pb__text" :class="{ 'pb__text--clamp': !expanded }">{{ text }}<span v-if="expanded && noOfficial" class="pb__note">「只用官方直连」暂不可用：{{ NO_OFFICIAL_TEXT }}。</span></span>
      <span class="pb__acts">
        <button type="button" class="pb__toggle" :aria-expanded="expanded" @click="expanded = !expanded">{{ expanded ? '收起' : '展开' }}</button>
        <span class="pb__sep">·</span>
        <span v-if="noOfficial" class="pb__link pb__link--off pb__link--fold" aria-disabled="true" :title="NO_OFFICIAL_TEXT">只用官方直连</span>
        <router-link v-else to="/buy/routing?adv=1" class="pb__link pb__link--fold">只用官方直连</router-link>
      </span>
    </template>
    <template v-else>{{ text }}</template>
    <template v-if="!fold" #action>
      <!-- 「只用官方直连挂牌」开关与披露同一位置：开关在路由偏好页的高级设置里；全站没有官方直连挂牌时置灰 -->
      <span v-if="noOfficial" class="pb__link pb__link--off" aria-disabled="true">设置（{{ NO_OFFICIAL_TEXT }}）</span>
      <router-link v-else to="/buy/routing?adv=1" class="pb__link">设置</router-link>
    </template>
  </a-alert>
  <div v-else-if="collapsed" class="pb__mini">
    <a-tooltip content="查看隐私提示" mini>
      <button type="button" class="pb__icon" aria-label="查看隐私提示" @click="reopen"><IconExclamationCircle /></button>
    </a-tooltip>
  </div>
</template>

<style scoped>
.pb { border-radius: var(--st-radius-btn); }
.pb__link { font-size: 13px; color: var(--st-primary-fill); text-decoration: none; margin-left: 8px; white-space: nowrap; }
.pb__link--fold { margin-left: 0; }
.pb__link--off { color: var(--st-text-4); cursor: not-allowed; }
.pb__text { display: block; }
.pb__text--clamp { overflow: hidden; display: -webkit-box; -webkit-line-clamp: 2; line-clamp: 2; -webkit-box-orient: vertical; }
.pb__acts { display: flex; align-items: center; margin-top: 4px; font-size: 13px; }
.pb--fold :deep(.arco-alert-content-wrapper),
.pb--fold :deep(.arco-alert-body) { min-width: 0; }
.pb__toggle, .pb__icon { padding: 0; border: 0; background: transparent; cursor: pointer; color: var(--st-primary-active); }
.pb__toggle { font-size: 13px; white-space: nowrap; }
@media (min-width: 768px) {
  .pb--fold :deep(.arco-alert-content) { display: flex; gap: 16px; align-items: baseline; }
  .pb__text--clamp { -webkit-line-clamp: 1; line-clamp: 1; }
  .pb__acts { flex-shrink: 0; margin: 0 0 0 auto; }
}
.pb__note { margin-left: 4px; color: var(--st-text-3); }
.pb__sep { color: var(--st-text-4); margin: 0 6px; }
.pb__mini { display: flex; justify-content: flex-end; margin: -8px 0; }
.pb__icon { color: var(--st-text-3); cursor: pointer; font-size: 16px; display: inline-flex; }
</style>
