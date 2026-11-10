import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';
export default defineConfig({
  base: '/drive/',
  plugins: [react()],
  server: { port: 5173, proxy: { '/v1': 'http://127.0.0.1:8080', '/s': 'http://127.0.0.1:8080' } },
  build: { target: 'es2022', chunkSizeWarningLimit: 850 },
});
