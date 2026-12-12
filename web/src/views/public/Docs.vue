<script setup lang="ts">
/**
 * 站内开发者文档（路由 /docs、/docs/:slug，游客可看）。
 * 桌面：左侧导航（带搜索，按标题 / 关键词过滤）+ 正文 + 右侧本页目录；窄屏：导航折叠到顶部「文档目录」，不显示右侧目录。
 * 内容是 Docs/pages/*.ts 的结构化数据（纯数据、可单测），行内标记逐段渲染，不用 v-html。
 * 代码里的 {{BASE}} 换成接入地址：登录后用 GET /api/console/me 的 api_base_url，游客用 GET /api/market/api-base（生产环境网页与推理接口不同域名），都拿不到时用当前域名。
 * 浏览器标题「页面名 - 开发者文档 - SpeedToken」，并写 meta description（SEO）。
 */
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import { IconCopy, IconSearch, IconMenu, IconDownload } from '@arco-design/web-vue/es/icon'
import { useSessionStore } from '@/stores/session'
import { ERROR_MESSAGES } from '@/api/errors'
import { getAPIBase } from '@/api/docs'
import { copyToClipboard } from '@/utils/clipboard'
import {
  DEFAULT_DOC, DOC_NAV, docTitle, fillBase, filterNav, headingId, isInternalLink, neighbors, normalizeBase, parseInline, stripInline, tocOf,
  type Block,
} from './Docs/docs-core'
import { PAGE_MAP } from './Docs/pages'
import { CONSOLE_ERRORS, V1_ERRORS, errorRows } from './Docs/errorTable'

const route = useRoute()
const session = useSessionStore()

const slug = computed(() => String(route.params.slug || DEFAULT_DOC))
const page = computed(() => PAGE_MAP[slug.value])
const toc = computed(() => (page.value ? tocOf(page.value) : []))
const around = computed(() => neighbors(slug.value))

const query = ref('')
const nav = computed(() => filterNav(DOC_NAV, query.value))
const navOpen = ref(false)

const ERR_ROWS = { v1: errorRows(V1_ERRORS, ERROR_MESSAGES), console: errorRows(CONSOLE_ERRORS, ERROR_MESSAGES) }

// 接入地址（不带 /v1）
const guestBase = ref('')
const base = computed(() => normalizeBase(session.account?.api_base_url || guestBase.value, window.location.origin))
onMounted(async () => {
  await session.ensureLoaded()
  if (session.account?.api_base_url) return
  try {
    guestBase.value = (await getAPIBase()).anthropic_base_url
  } catch {
    // 拿不到就用当前域名
  }
})

const fill = (s: string) => fillBase(s, base.value)
const segs = (s: string) => parseInline(fill(s))

async function copy(code: string) {
  if (await copyToClipboard(fill(code))) Message.success('已复制')
  else Message.error('复制失败，请手动选择复制')
}

// 标题与 meta description（afterEach 先写了路由标题，这里在它之后覆盖）
let metaEl: HTMLMetaElement | null = null
let prevDesc: string | null = null
function applyMeta() {
  document.title = docTitle(page.value)
  if (!metaEl) {
    metaEl = document.querySelector('meta[name="description"]')
    if (!metaEl) {
      metaEl = document.createElement('meta')
      metaEl.name = 'description'
      document.head.appendChild(metaEl)
    } else prevDesc = metaEl.content
  }
  metaEl.content = page.value ? stripInline(fill(page.value.description)) : 'SpeedToken 开发者文档：接口参考、错误码、路由写法与客户端接入。'
}

// 锚点：路由的 scrollBehavior 固定回顶部，带 #锚点 进来时稍后再滚到对应标题
function scrollToHash(hash: string) {
  if (!hash) return
  const id = decodeURIComponent(hash.replace(/^#/, ''))
  setTimeout(() => document.getElementById(id)?.scrollIntoView({ block: 'start' }), 60)
}
function jump(id: string) {
  document.getElementById(id)?.scrollIntoView({ block: 'start', behavior: 'smooth' })
  history.replaceState(history.state, '', `#${encodeURIComponent(id)}`)
}

// 右侧目录高亮当前小节
const activeId = ref('')
function onScroll() {
  let cur = ''
  for (const t of toc.value) {
    const el = document.getElementById(t.id)
    if (el && el.getBoundingClientRect().top <= 120) cur = t.id
  }
  activeId.value = cur || toc.value[0]?.id || ''
}

watch(
  () => [slug.value, route.hash] as const,
  ([, hash]) => {
    navOpen.value = false
    applyMeta()
    nextTick(() => {
      scrollToHash(hash)
      onScroll()
    })
  },
  { immediate: true },
)
watch(base, applyMeta)
onMounted(() => window.addEventListener('scroll', onScroll, { passive: true }))
onBeforeUnmount(() => {
  window.removeEventListener('scroll', onScroll)
  if (metaEl && prevDesc !== null) metaEl.content = prevDesc
})

const blockKey = (b: Block, i: number) => `${slug.value}-${i}-${b.t}`
</script>

<template>
  <div class="dz">
    <!-- 左侧导航（窄屏折叠） -->
    <aside class="dz__nav" :class="{ 'is-open': navOpen }" aria-label="文档目录">
      <button type="button" class="dz__nav-toggle" :aria-expanded="navOpen" @click="navOpen = !navOpen">
        <IconMenu /> 文档目录<span class="dz__nav-cur">{{ page?.title }}</span>
      </button>
      <div class="dz__nav-body">
        <div class="dz__search">
          <IconSearch class="dz__search-icon" />
          <input v-model="query" type="search" placeholder="搜索文档标题" aria-label="搜索文档标题" />
        </div>
        <nav>
          <div v-for="s in nav" :key="s.title" class="dz__group">
            <div class="dz__group-title">{{ s.title }}</div>
            <router-link
              v-for="it in s.items"
              :key="it.slug"
              :to="`/docs/${it.slug}`"
              class="dz__link"
              :class="{ 'is-active': it.slug === slug }"
              :aria-current="it.slug === slug ? 'page' : undefined"
            >
              {{ it.title }}
            </router-link>
          </div>
          <p v-if="!nav.length" class="dz__empty">没有匹配的页面</p>
        </nav>
      </div>
    </aside>

    <!-- 正文 -->
    <article class="dz__main">
      <template v-if="page">
        <div class="dz__crumb">开发者文档</div>
        <h1 class="dz__h1">{{ page.title }}</h1>
        <p class="dz__lead">
          <template v-for="(sg, j) in segs(page.description)" :key="j">
            <code v-if="sg.k === 'code'">{{ sg.v }}</code><template v-else>{{ sg.v }}</template>
          </template>
        </p>

        <template v-for="(b, i) in page.blocks" :key="blockKey(b, i)">
          <h2 v-if="b.t === 'h2'" :id="headingId(b, i)" class="dz__h2">
            <a :href="`#${headingId(b, i)}`" class="dz__anchor" @click.prevent="jump(headingId(b, i))">{{ stripInline(b.text) }}</a>
          </h2>
          <h3 v-else-if="b.t === 'h3'" :id="headingId(b, i)" class="dz__h3">
            <a :href="`#${headingId(b, i)}`" class="dz__anchor" @click.prevent="jump(headingId(b, i))">{{ stripInline(b.text) }}</a>
          </h3>

          <p v-else-if="b.t === 'p'" class="dz__p">
            <template v-for="(sg, j) in segs(b.text)" :key="j">
              <code v-if="sg.k === 'code'">{{ sg.v }}</code>
              <b v-else-if="sg.k === 'b'">{{ sg.v }}</b>
              <template v-else-if="sg.k === 'link'">
                <router-link v-if="isInternalLink(sg.href)" :to="sg.href">{{ sg.v }}</router-link>
                <a v-else :href="sg.href" target="_blank" rel="noopener">{{ sg.v }}</a>
              </template>
              <template v-else>{{ sg.v }}</template>
            </template>
          </p>

          <div v-else-if="b.t === 'note'" class="dz__note" :class="b.tone === 'warn' ? 'is-warn' : 'is-info'">
            <template v-for="(sg, j) in segs(b.text)" :key="j">
              <code v-if="sg.k === 'code'">{{ sg.v }}</code>
              <b v-else-if="sg.k === 'b'">{{ sg.v }}</b>
              <template v-else-if="sg.k === 'link'">
                <router-link v-if="isInternalLink(sg.href)" :to="sg.href">{{ sg.v }}</router-link>
                <a v-else :href="sg.href" target="_blank" rel="noopener">{{ sg.v }}</a>
              </template>
              <template v-else>{{ sg.v }}</template>
            </template>
          </div>

          <component :is="b.ordered ? 'ol' : 'ul'" v-else-if="b.t === 'list'" class="dz__list">
            <li v-for="(item, k) in b.items" :key="k">
              <template v-for="(sg, j) in segs(item)" :key="j">
                <code v-if="sg.k === 'code'">{{ sg.v }}</code>
                <b v-else-if="sg.k === 'b'">{{ sg.v }}</b>
                <template v-else-if="sg.k === 'link'">
                  <router-link v-if="isInternalLink(sg.href)" :to="sg.href">{{ sg.v }}</router-link>
                  <a v-else :href="sg.href" target="_blank" rel="noopener">{{ sg.v }}</a>
                </template>
                <template v-else>{{ sg.v }}</template>
              </template>
            </li>
          </component>

          <div v-else-if="b.t === 'code'" class="dz__code">
            <div class="dz__code-bar">
              <span>{{ b.title || b.lang || 'code' }}</span>
              <button type="button" class="dz__copy" aria-label="复制代码" @click="copy(b.code)"><IconCopy /> 复制</button>
            </div>
            <pre><code>{{ fill(b.code) }}</code></pre>
          </div>

          <div v-else-if="b.t === 'table'" class="dz__scroll">
            <table class="dz__table">
              <thead>
                <tr><th v-for="h in b.head" :key="h">{{ h }}</th></tr>
              </thead>
              <tbody>
                <tr v-for="(row, r) in b.rows" :key="r">
                  <td v-for="(cell, c) in row" :key="c">
                    <template v-for="(sg, j) in segs(cell)" :key="j">
                      <code v-if="sg.k === 'code'">{{ sg.v }}</code>
                      <b v-else-if="sg.k === 'b'">{{ sg.v }}</b>
                      <template v-else-if="sg.k === 'link'">
                        <router-link v-if="isInternalLink(sg.href)" :to="sg.href">{{ sg.v }}</router-link>
                        <a v-else :href="sg.href" target="_blank" rel="noopener">{{ sg.v }}</a>
                      </template>
                      <template v-else>{{ sg.v }}</template>
                    </template>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>

          <div v-else-if="b.t === 'errors'" class="dz__scroll">
            <table class="dz__table dz__table--err">
              <thead>
                <tr><th>错误码</th><th>HTTP 状态</th><th>含义</th><th>常见原因</th><th>处理方法</th></tr>
              </thead>
              <tbody>
                <tr v-for="e in ERR_ROWS[b.scope]" :id="`err-${e.code}`" :key="e.code">
                  <td><code>{{ e.code }}</code></td>
                  <td class="dz__num">{{ e.status }}</td>
                  <td>{{ e.meaning }}</td>
                  <td>{{ e.when }}</td>
                  <td>
                    {{ e.fix }}
                    <router-link v-if="e.help && session.loggedIn" :to="e.help" class="dz__help">去处理 ›</router-link>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>

          <div v-else-if="b.t === 'openapi'" class="dz__openapi">
            <a href="/openapi.json" download="speedtoken-openapi.json" class="dz__btn"><IconDownload /> 下载 openapi.json</a>
            <a href="/openapi.json" target="_blank" rel="noopener" class="dz__btn is-ghost">在新窗口查看</a>
          </div>
        </template>

        <nav class="dz__pager" aria-label="翻页">
          <router-link v-if="around.prev" :to="`/docs/${around.prev.slug}`" class="dz__pager-a">‹ {{ around.prev.title }}</router-link>
          <span v-else />
          <router-link v-if="around.next" :to="`/docs/${around.next.slug}`" class="dz__pager-a is-next">{{ around.next.title }} ›</router-link>
        </nav>
      </template>

      <div v-else class="dz__missing">
        <h1 class="dz__h1">页面不存在</h1>
        <p class="dz__p">没有找到这篇文档，可能已改名。<router-link :to="`/docs/${DEFAULT_DOC}`">回到快速开始</router-link></p>
      </div>
    </article>

    <!-- 右侧本页目录 -->
    <aside v-if="toc.length" class="dz__toc" aria-label="本页目录">
      <div class="dz__toc-title">本页内容</div>
      <a
        v-for="t in toc"
        :key="t.id"
        :href="`#${t.id}`"
        class="dz__toc-a"
        :class="{ 'is-sub': t.level === 3, 'is-active': t.id === activeId }"
        @click.prevent="jump(t.id)"
      >{{ t.text }}</a>
    </aside>
  </div>
</template>

<style scoped>
.dz {
  display: grid;
  grid-template-columns: 210px minmax(0, 1fr) 180px;
  gap: 28px;
  align-items: start;
  padding-top: 20px;
  --dz-sticky: calc(var(--st-topbar-h) + 16px);
}
.dz__nav, .dz__toc { position: sticky; top: var(--dz-sticky); max-height: calc(100vh - var(--dz-sticky) - 16px); overflow-y: auto; }
.dz__nav-toggle { display: none; }
.dz__search { position: relative; margin-bottom: 12px; }
.dz__search input {
  width: 100%; box-sizing: border-box; height: 32px; padding: 0 10px 0 30px; font-size: 13px;
  border: 1px solid var(--st-border-input); border-radius: var(--st-radius-input); background: var(--st-bg-card); color: var(--st-text-1); outline: none;
}
.dz__search input:focus { border-color: var(--st-primary); }
.dz__search-icon { position: absolute; left: 9px; top: 9px; color: var(--st-text-3); font-size: 14px; }
.dz__group { margin-bottom: 14px; }
.dz__group-title { font-size: 12px; color: var(--st-text-3); padding: 0 8px 4px; }
.dz__link { display: block; padding: 6px 8px; font-size: 14px; line-height: 20px; color: var(--st-text-2); text-decoration: none; border-radius: 4px; }
.dz__link:hover { background: var(--st-row-hover); color: var(--st-text-1); }
.dz__link.is-active { background: var(--st-primary-light); color: var(--st-primary); font-weight: 500; }
.dz__empty { font-size: 13px; color: var(--st-text-3); padding: 0 8px; }

.dz__main { min-width: 0; max-width: 820px; padding-bottom: 40px; color: var(--st-text-1); }
.dz__crumb { font-size: 12px; color: var(--st-text-3); }
.dz__h1 { font-size: 26px; line-height: 36px; margin: 4px 0 8px; font-weight: 600; }
.dz__lead { font-size: 15px; line-height: 24px; color: var(--st-text-2); margin: 0 0 16px; }
.dz__h2 { font-size: 20px; line-height: 28px; margin: 28px 0 10px; padding-top: 4px; font-weight: 600; scroll-margin-top: var(--dz-sticky); }
.dz__h3 { font-size: 16px; line-height: 24px; margin: 20px 0 8px; font-weight: 600; scroll-margin-top: var(--dz-sticky); }
.dz__anchor { color: inherit; text-decoration: none; }
.dz__anchor:hover::after { content: ' #'; color: var(--st-text-4); }
.dz__p, .dz__list { font-size: 14px; line-height: 24px; margin: 8px 0; }
.dz__list { padding-left: 22px; }
.dz__list li { margin: 4px 0; }
.dz__main :deep(code), .dz__main code { font-family: var(--st-mono); font-size: 12.5px; background: var(--st-bg-page); border: 1px solid var(--st-table-line); border-radius: 3px; padding: 0 4px; word-break: break-word; }
.dz__main a { color: var(--st-primary); text-decoration: none; }
.dz__main a:hover { text-decoration: underline; }
.dz__note { font-size: 14px; line-height: 22px; margin: 12px 0; padding: 10px 14px; border-radius: 4px; border-left: 3px solid; }
.dz__note.is-info { background: var(--st-info-light); border-color: var(--st-primary); }
.dz__note.is-warn { background: var(--st-warning-light); border-color: var(--st-warning); }

.dz__code { margin: 10px 0 14px; border: 1px solid var(--st-table-line); border-radius: 6px; overflow: hidden; background: var(--st-ink, #1d2129); }
.dz__code-bar { display: flex; justify-content: space-between; align-items: center; padding: 4px 8px 4px 12px; font-size: 12px; color: #c9cdd4; background: rgba(255, 255, 255, 0.06); }
.dz__copy { display: inline-flex; align-items: center; gap: 4px; border: 0; background: transparent; color: #c9cdd4; cursor: pointer; font-size: 12px; padding: 2px 6px; border-radius: 3px; }
.dz__copy:hover { background: rgba(255, 255, 255, 0.12); color: #fff; }
.dz__code pre { margin: 0; padding: 12px 14px; overflow-x: auto; }
.dz__code pre code { font-family: var(--st-mono); font-size: 12.5px; line-height: 20px; color: #e5e6eb; background: transparent; border: 0; padding: 0; white-space: pre; word-break: normal; }

.dz__scroll { overflow-x: auto; margin: 10px 0 14px; }
.dz__table { width: 100%; border-collapse: collapse; font-size: 13px; line-height: 20px; }
.dz__table th, .dz__table td { border: 1px solid var(--st-table-line); padding: 8px 10px; text-align: left; vertical-align: top; }
.dz__table th { background: var(--st-bg-page); font-weight: 500; color: var(--st-text-2); white-space: nowrap; }
.dz__table--err td:first-child { white-space: nowrap; }
.dz__table--err { min-width: 640px; }
.dz__table--err th:nth-child(3), .dz__table--err td:nth-child(3) { min-width: 110px; }
.dz__num { white-space: nowrap; font-variant-numeric: tabular-nums; }
.dz__help { margin-left: 4px; white-space: nowrap; }

.dz__openapi { display: flex; gap: 10px; flex-wrap: wrap; margin: 12px 0; }
.dz__btn { display: inline-flex; align-items: center; gap: 6px; height: 32px; padding: 0 14px; border-radius: var(--st-radius-btn); background: var(--st-primary); color: #fff !important; font-size: 14px; text-decoration: none !important; }
.dz__btn.is-ghost { background: var(--st-bg-card); color: var(--st-primary) !important; border: 1px solid var(--st-primary); }

.dz__pager { display: flex; justify-content: space-between; gap: 12px; margin-top: 36px; padding-top: 16px; border-top: 1px solid var(--st-table-line); }
.dz__pager-a { font-size: 14px; }

.dz__toc { font-size: 13px; border-left: 1px solid var(--st-table-line); padding-left: 12px; }
.dz__toc-title { color: var(--st-text-3); font-size: 12px; margin-bottom: 6px; }
.dz__toc-a { display: block; color: var(--st-text-2); text-decoration: none; line-height: 18px; padding: 4px 0; }
.dz__toc-a.is-sub { padding-left: 12px; font-size: 12px; }
.dz__toc-a:hover { color: var(--st-text-1); }
.dz__toc-a.is-active { color: var(--st-primary); }

@media (max-width: 1199px) {
  .dz { grid-template-columns: 200px minmax(0, 1fr); }
  .dz__toc { display: none; }
}
@media (max-width: 767px) {
  .dz { display: block; padding-top: 12px; }
  .dz__nav { position: static; max-height: none; margin-bottom: 12px; border: 1px solid var(--st-table-line); border-radius: 6px; background: var(--st-bg-card); }
  .dz__nav-toggle { display: flex; align-items: center; gap: 8px; width: 100%; height: 42px; padding: 0 12px; border: 0; background: transparent; font-size: 14px; color: var(--st-text-1); cursor: pointer; }
  .dz__nav-cur { margin-left: auto; color: var(--st-text-3); font-size: 13px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; max-width: 55%; }
  .dz__nav-body { display: none; padding: 0 12px 8px; }
  .dz__nav.is-open .dz__nav-body { display: block; }
  .dz__h1 { font-size: 22px; line-height: 30px; }
}
</style>
