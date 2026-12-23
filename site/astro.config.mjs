import { defineConfig } from 'astro/config';
import mdx from '@astrojs/mdx';
import { unified } from '@astrojs/markdown-remark';
import tailwindcss from '@tailwindcss/vite';
import { remarkBasePath } from './remark-base-path.mjs';
import { remarkMermaid } from './remark-mermaid.mjs';
import { remarkRegoPrism } from './remark-rego-prism.mjs';

// Get base path from environment variable
// For main branch: ASTRO_BASE=/memory-service/
// For tags: ASTRO_BASE=/memory-service/docs/v1.0.0/
const base = process.env.ASTRO_BASE || '/';

// Get site URL (for canonical URLs, sitemaps, etc.)
const site = process.env.ASTRO_SITE || 'https://chirino.github.io';

// Get project version from environment variable (default: 999-SNAPSHOT)
const projectVersion = process.env.PROJECT_VERSION || '999-SNAPSHOT';

export default defineConfig({
  site,
  base,
  integrations: [mdx()],
  // Keep the whitespace between inline elements. Astro 7 defaults to 'jsx', which removes it.
  compressHTML: true,
  vite: {
    plugins: [tailwindcss()],
    build: {
      // Astro 7 targets esnext, which drops prefixes such as -webkit-backdrop-filter that Safari before 18 needs.
      cssTarget: ['chrome111', 'edge111', 'firefox128', 'safari16.4', 'ios16.4'],
    },
    define: {
      'import.meta.env.PROJECT_VERSION': JSON.stringify(projectVersion),
    },
  },
  markdown: {
    processor: unified({
      remarkPlugins: [remarkMermaid, remarkRegoPrism, remarkBasePath],
    }),
    shikiConfig: {
      theme: 'github-dark',
      wrap: true,
    },
  },
  build: {
    format: 'directory',
  },
});
