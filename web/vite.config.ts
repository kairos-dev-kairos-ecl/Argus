import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

// Where argus runs. The Host header goes there unchanged, because the server compares
// it with the origin of the page before it opens a live stream.
const argus = process.env.ARGUS_API_URL ?? 'http://localhost:8080'

// https://vite.dev/config/
export default defineConfig({
  plugins: [react()],
  server: {
    port: 5173,
    proxy: {
      '/api': { target: argus },
      '/v1': { target: argus, ws: true }, // with the stream at /v1/signals/stream
    }
  },
  build: {
    outDir: 'dist',
    sourcemap: false
  }
})
