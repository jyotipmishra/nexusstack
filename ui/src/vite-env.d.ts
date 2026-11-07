/// <reference types="vite/client" />

interface ImportMetaEnv {
  /** "live" reads server status from the admin API. Anything else uses example data only. */
  readonly VITE_NEXUS_API?: string;
}

interface ImportMeta {
  readonly env: ImportMetaEnv;
}
