interface NavigatorWithKeyboard extends Navigator {
  keyboard?: {
    lock?: (keyCodes?: string[]) => Promise<void>
    unlock?: () => void
  }
}

const LOCKED_KEYS = ['Escape', 'Tab', 'KeyN', 'KeyT', 'KeyW']

/** True when the browser exposes the Keyboard Lock API in a secure context. */
export function supportsKeyboardLock(): boolean {
  if (typeof window === 'undefined' || !window.isSecureContext) return false
  const nav = navigator as NavigatorWithKeyboard
  return (
    typeof document.documentElement?.requestFullscreen === 'function' &&
    typeof nav.keyboard?.lock === 'function'
  )
}

/** True when running inside an installed standalone PWA window. */
export function isStandalonePWA(): boolean {
  if (typeof window === 'undefined') return false
  if (window.matchMedia?.('(display-mode: standalone)').matches) return true
  return (navigator as Navigator & { standalone?: boolean }).standalone === true
}

export async function enterFullscreenKeyboardLock(): Promise<boolean> {
  if (!supportsKeyboardLock()) return false
  try {
    if (!document.fullscreenElement) {
      await document.documentElement.requestFullscreen()
    }
    const nav = navigator as NavigatorWithKeyboard
    await nav.keyboard?.lock?.(LOCKED_KEYS)
    return true
  } catch {
    return false
  }
}

export async function exitFullscreenKeyboardLock(): Promise<void> {
  try {
    const nav = navigator as NavigatorWithKeyboard
    nav.keyboard?.unlock?.()
  } catch {
    // Ignore unlock failures.
  }
  try {
    if (document.fullscreenElement) {
      await document.exitFullscreen()
    }
  } catch {
    // Ignore exit fullscreen failures.
  }
}
