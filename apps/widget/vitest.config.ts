import { defineConfig } from 'vitest/config';
import { svelte } from '@sveltejs/vite-plugin-svelte';

export default defineConfig({
  plugins: [
    svelte({
      hot: false,
      dynamicCompileOptions: ({ filename }) =>
        filename.endsWith('ArenaTickets.svelte') ? { customElement: true } : undefined,
    }),
  ],
  test: {
    environment: 'node',
    globals: false,
    include: ['src/**/*.test.ts'],
  },
});
