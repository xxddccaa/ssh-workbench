import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'
import tailwindcss from '@tailwindcss/vite'

export default defineConfig({
  plugins: [react(), tailwindcss()],
  build: {
    outDir: 'dist/app',
    emptyOutDir: true,
    sourcemap: false,
    rolldownOptions: {
      output: {
        codeSplitting: {
          groups: [
            { name: 'vendor-react', test: /node_modules[\\/](react|react-dom|scheduler)[\\/]/, priority: 30 },
            { name: 'vendor-xterm', test: /node_modules[\\/]@xterm[\\/]/, priority: 25 },
            { name: 'vendor-ui', test: /node_modules[\\/](@dnd-kit|react-resizable-panels|@tanstack|lucide-react)[\\/]/, priority: 20 },
          ],
        },
      },
    },
  },
  server: {
    host: '127.0.0.1',
    port: 5173,
    strictPort: true,
    proxy: {
      '/api': { target: 'http://127.0.0.1:8622', changeOrigin: true },
      '/ws': { target: 'ws://127.0.0.1:8622', changeOrigin: true, ws: true },
    },
  },
})
