import { defineConfig, type Plugin } from 'vite'
import vue from '@vitejs/plugin-vue'
import { fileURLToPath, URL } from 'node:url'
import { readdirSync, readFileSync, statSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'
import { constants, gzipSync } from 'node:zlib'

/**
 * 构建时预压缩：给 dist 里 1KB 以上的 js / css / html / svg / json 生成同名 .gz（最高压缩级别），
 * 生产 Nginx 开 gzip_static 直接发，不再每次请求实时压缩。只用 Node 自带的 zlib，不加依赖。
 * brotli（.br）要 Nginx 装 ngx_brotli 模块才发得出去，官方镜像没有，暂不生成。
 */
function precompress(): Plugin {
  let outDir = 'dist'
  const walk = (dir: string): string[] =>
    readdirSync(dir).flatMap((name) => {
      const p = join(dir, name)
      return statSync(p).isDirectory() ? walk(p) : [p]
    })
  return {
    name: 'st-precompress',
    apply: 'build',
    configResolved(c) {
      outDir = fileURLToPath(new URL(c.build.outDir, `file://${c.root}/`))
    },
    closeBundle() {
      for (const f of walk(outDir)) {
        if (!/\.(js|css|html|svg|json)$/.test(f)) continue
        const raw = readFileSync(f)
        if (raw.length < 1024) continue
        const gz = gzipSync(raw, { level: constants.Z_BEST_COMPRESSION })
        if (gz.length < raw.length) writeFileSync(f + '.gz', gz)
      }
    },
  }
}

export default defineConfig({
  plugins: [vue(), precompress()],
  resolve: { alias: { '@': fileURLToPath(new URL('./src', import.meta.url)) } },
  server: {
    host: '127.0.0.1',
    proxy: {
      '/api': 'http://127.0.0.1:18080',
      '/v1': 'http://127.0.0.1:18080',
    },
  },
  build: {
    // 按需注册后组件库包约 640KB（未压缩），仍超默认 500KB 提示线
    chunkSizeWarningLimit: 700,
    rollupOptions: {
      output: {
        // 只显式指定常驻核心库；二维码、dayjs 等跟着用到它的页面进各自的异步包，不再全部塞进首屏 vendor。
        // 组件库只含 plugins/arco.ts 注册的组件及其依赖（按需注册后约为全量的六成）。
        manualChunks(id) {
          if (!id.includes('node_modules')) return
          if (/node_modules\/(\.pnpm\/[^/]+\/node_modules\/)?(@vue|vue|vue-router|pinia)\//.test(id)) return 'vue'
          if (id.includes('@arco-design')) return 'arco'
          if (id.includes('echarts') || id.includes('zrender')) return 'echarts'
          return undefined
        },
      },
    },
  },
})
