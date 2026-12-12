<script setup lang="ts">
import { Message } from '@arco-design/web-vue'
import { computed, ref } from 'vue'
import { useRoute } from 'vue-router'
import { AGREEMENT_NAME, getCurrentAgreements, type AgreementVersion } from '@/api/auth'
import TokenRoutes from '@/components/TokenRoutes.vue'
import BrandLogo from '@/components/BrandLogo.vue'
import SiteBeian from '@/components/SiteBeian.vue'
import { DOCS_URL } from '@/config'
import SourceLink from '@/components/SourceLink.vue'
import AgreementModal from '@/views/public/Login/AgreementModal.vue'

const route = useRoute()
const aside = computed(() => route.meta.authAside !== false && !route.meta.adminAuth)
const isAdmin = computed(() => !!route.meta.adminAuth)
const year = new Date().getFullYear()

// 页脚协议入口：打开协议弹窗，正文仍取 /api/agreements/{id}/content
const viewing = ref<AgreementVersion | null>(null)
const viewVisible = ref(false)
async function openAgreement(kind: 'user_service' | 'privacy') {
  let list: AgreementVersion[] = []
  try {
    list = (await getCurrentAgreements({ silent: true })) ?? []
  } catch {
    list = []
  }
  const a = list.find((x) => x.kind === kind)
  if (!a) {
    Message.info(`《${AGREEMENT_NAME[kind]}》暂未发布`)
    return
  }
  viewing.value = a
  viewVisible.value = true
}
</script>

<template>
  <div class="st-auth">
    <header class="st-auth__top">
      <BrandLogo :admin="isAdmin" :to="isAdmin ? '/admin/login' : '/hall'" />
      <nav v-if="!isAdmin" class="st-auth__nav" aria-label="平台导航">
        <router-link to="/hall">模型</router-link>
        <router-link to="/pricing">实时价格</router-link>
        <router-link :to="{ path: '/hall', query: { view: 'market' } }">市场</router-link>
        <a :href="DOCS_URL" target="_blank" rel="noopener">文档</a>
        <router-link to="/help/billing">计费细则</router-link>
      </nav>
    </header>

    <main class="st-auth__main">
      <div class="st-auth__visual">
        <TokenRoutes />
        <div v-if="aside" class="st-auth__aside">
          <h2>一个 Key，调用主流大模型</h2>
          <p>挂牌通过平台验真后才上架，按实际用量计费</p>
        </div>
      </div>
      <section class="st-auth__card">
        <router-view />
      </section>
    </main>

    <footer class="st-auth__foot">
      © {{ year }} SpeedToken
      <template v-if="!isAdmin">
        <span class="sep">·</span><button type="button" @click="openAgreement('user_service')">用户服务协议</button>
        <span class="sep">·</span><button type="button" @click="openAgreement('privacy')">隐私政策</button>
      </template>
      <SiteBeian /><SourceLink />
    </footer>
    <AgreementModal v-if="!isAdmin" v-model:visible="viewVisible" :agreement="viewing" />
  </div>
</template>

<style scoped>
.st-auth {
  position: relative;
  isolation: isolate;
  min-height: 100vh;
  min-height: 100dvh;
  display: flex;
  flex-direction: column;
  overflow: clip;
  background: linear-gradient(114deg, #0c1934, #101937 42%, var(--st-login-bg) 95%);
  color: white;
}
.st-auth__top {
  --st-brand-size: 25px;
  display: flex;
  align-items: center;
  justify-content: space-between;
  min-height: 75px;
  padding-inline: 28px;
  gap: 24px;
  background: linear-gradient(#15181fcc, transparent);
}
.st-auth__nav { display: flex; gap: 28px; }
.st-auth__nav a { color: #e0e5ef; text-decoration: none; }
.st-auth__nav a:hover { color: white; text-decoration: underline; text-underline-offset: 5px; }
.st-auth__main {
  position: relative;
  display: flex;
  flex: 1;
  align-items: center;
  justify-content: center;
  gap: 40px;
  padding: 26px 24px 38px;
}
.st-auth__visual {
  position: absolute;
  inset-inline-start: 0;
  top: 50%;
  transform: translateY(-50%);
  width: 100%;
  z-index: -1;
  pointer-events: none;
  opacity: .55;
  text-align: center;
}
.st-auth__aside { display: none; }
.st-auth__aside h2 { margin: 0; font-size: clamp(26px, 2.3vw, 36px); line-height: 1.4; }
.st-auth__aside p { margin: 10px 0 0; font-size: 15px; color: #b5c4dd; }
.st-auth__card {
  flex: none;
  width: min(460px, 100%);
  overflow-wrap: anywhere;
  padding: 0 var(--st-auth-inset, 29px) 34px;
  background: var(--st-bg-card);
  color: var(--st-text-1);
  border: 1px solid #ffffff1f;
  border-radius: var(--st-radius-card);
  box-shadow: var(--st-shadow-login);
}
.st-auth__foot {
  margin: 16px 20px 0;
  padding: 16px 12px 18px;
  border-top: 1px solid #ffffff1f;
  color: #c9cdd4;
  font-size: 13px;
  line-height: 20px;
  text-align: center;
  overflow-wrap: anywhere;
}
.st-auth__foot button { border: none; background: transparent; padding: 0; color: inherit; cursor: pointer; }
.st-auth__foot button:hover { color: white; text-decoration: underline; }
.st-auth__foot .sep { margin: 0 8px; }
@media (min-width: 1100px) {
  .st-auth__main {
    --form-margin: clamp(56px, 10vw, 190px);
    justify-content: flex-end;
    padding-inline: var(--form-margin);
  }
  .st-auth__visual { width: calc(100% - 460px - var(--form-margin)); opacity: 1; }
  .st-auth__aside { display: block; margin-top: -5%; }
}
@media (max-width: 767px) {
  /* 窄屏只占表单下方的剩余空间，长表单不为插图额外滚动。 */
  .st-auth__visual {
    position: relative;
    order: 1;
    flex: 1;
    overflow: hidden;
    top: auto;
    transform: none;
    opacity: .7;
  }
  .st-auth__visual .token-routes {
    position: absolute;
    inset: 0;
    height: 100%;
    max-height: 310px;
  }
  .st-auth__top { --st-brand-size: 22px; min-height: 56px; padding-inline: 16px; gap: 16px; }
  .st-auth__nav { min-width: 0; gap: 16px; overflow-x: auto; white-space: nowrap; scrollbar-width: none; }
  .st-auth__nav a { flex: none; font-size: 13px; }
  .st-auth__main { flex-direction: column; justify-content: flex-start; gap: 0; padding: 24px 16px 12px; }
  .st-auth__card { --st-auth-inset: 20px; padding-bottom: 24px; }
  .st-auth__foot { margin-inline: 16px; padding-inline: 0; font-size: 12px; }
  .st-auth__foot :deep(.st-beian) { display: block; }
  .st-auth__foot :deep(.st-beian > .sep:first-child) { display: none; }
}
@media (max-width: 767px) and (max-height: 715px) {
  .st-auth__visual { display: none; }
}
@media (max-width: 519px) {
  .st-auth__top:has(.st-auth__nav) { flex-direction: column; gap: 8px; padding-top: 14px; }
  .st-auth__nav { width: 100%; justify-content: space-between; gap: 10px; }
  .st-auth__nav a { line-height: 36px; }
  .st-auth__main { padding-top: 14px; }
}
</style>
