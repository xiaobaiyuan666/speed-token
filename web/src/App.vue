<script setup lang="ts">
// Arco 默认语言即中文；这里只放全局容器，布局在 layouts/ 下按路由选择
// 页面顶部 2px 路由进度条：管理端、用户端、登录页共用
import DeviceVerification from '@/components/DeviceVerification.vue'
import NavProgress from '@/components/NavProgress.vue'
</script>

<template>
  <NavProgress />
  <router-view />
  <DeviceVerification />
</template>
