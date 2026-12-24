import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

// The build goes into internal/ui/dist, which the Go binary embeds and
// serves at /ui/. `npm run dev` proxies API calls to a scheduler on :8080.
const api = ['/jobs', '/codes', '/schedules', '/applications', '/me', '/stats', '/status', '/assistant', '/schedule-preview', '/runs', '/audit', '/users', '/login', '/logout', '/health']
export default defineConfig({
  plugins: [react()],
  base: '/ui/',
  build: { outDir: '../internal/ui/dist', emptyOutDir: true },
  server: { proxy: Object.fromEntries(api.map((p) => [p, 'http://localhost:8080'])) },
})
