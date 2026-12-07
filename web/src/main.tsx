import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import App from './App'
import { loadDemoServer } from './demo/demoLoader'
import { isDemoMode } from './demo/demoMode'
import './index.css'

async function bootstrap() {
  if (isDemoMode()) {
    await loadDemoServer()
  }
  createRoot(document.getElementById('root')!).render(
    <StrictMode>
      <App />
    </StrictMode>,
  )

  if (import.meta.env.PROD && typeof window !== 'undefined' && 'serviceWorker' in navigator) {
    window.addEventListener('load', () => {
      const swUrl = `${import.meta.env.BASE_URL}sw.js`
      navigator.serviceWorker.register(swUrl).catch(() => undefined)
    })
  }
}

void bootstrap()
