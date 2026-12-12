<script setup lang="ts">
/** 404：不在页面清单内，任何人可见。回到 /hall 的按钮叫「全部模型」 */
import EmptyState from '@/components/EmptyState.vue'
</script>

<template>
  <div class="st-page" style="padding-top: 40px">
    <div class="st-card">
      <EmptyState title="页面不存在" description="链接可能已失效，或者你没有访问权限。">
        <a-button type="primary" @click="$router.push('/hall')">全部模型</a-button>
      </EmptyState>
    </div>
  </div>
</template>
