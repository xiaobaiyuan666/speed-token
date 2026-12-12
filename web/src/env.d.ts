/// <reference types="vite/client" />
/// <reference types="@arco-design/web-vue/es/components" />
declare module '*.vue' {
  import type { DefineComponent } from 'vue'
  const component: DefineComponent<object, object, unknown>
  export default component
}

interface ImportMetaEnv {
  readonly VITE_DOCS_URL?: string
  readonly VITE_ENV_LABEL?: string
  readonly VITE_ICP_NO?: string
  readonly VITE_PSB_NO?: string
  readonly VITE_SOURCE_URL?: string
  readonly VITE_OPERATOR_NAME?: string
  readonly VITE_LICENSE_URL?: string
  readonly VITE_VATS_NO?: string
  readonly VITE_COMPLAINT_CONTACT?: string
  readonly VITE_RULES_URL?: string
}
interface ImportMeta {
  readonly env: ImportMetaEnv
}
