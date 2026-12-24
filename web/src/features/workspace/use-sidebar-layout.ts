import { useCallback, useEffect, useRef, useState, type PointerEvent as ReactPointerEvent } from 'react'

const SIDEBAR_WIDTH_STORAGE = 'sshw.sidebarWidth.v1'
const SIDEBAR_VIEW_STORAGE = 'sshw.sidebarView.v1'
const FILES_DOCK_STORAGE = 'sshw.filesDock.v1'
const DEFAULT_SIDEBAR_WIDTH = 280

function clampSidebarWidth(width: number): number {
  return Math.round(Math.min(560, Math.max(200, width)))
}

function loadSidebarWidth(): number {
  try {
    const raw = localStorage.getItem(SIDEBAR_WIDTH_STORAGE)
    if (raw) {
      const value = Number(raw)
      if (Number.isFinite(value)) return clampSidebarWidth(value)
    }
  } catch {
    // Ignore storage errors.
  }
  return DEFAULT_SIDEBAR_WIDTH
}

function loadSidebarView(): 'hosts' | 'files' {
  try {
    return localStorage.getItem(SIDEBAR_VIEW_STORAGE) === 'files' ? 'files' : 'hosts'
  } catch {
    return 'hosts'
  }
}

function loadFilesDock(): 'left' | 'right' {
  try {
    return localStorage.getItem(FILES_DOCK_STORAGE) === 'right' ? 'right' : 'left'
  } catch {
    return 'left'
  }
}

export function useSidebarLayout() {
  const [sidebar, setSidebar] = useState(true)
  const [sidebarWidth, setSidebarWidth] = useState(loadSidebarWidth)
  const [sidebarView, setSidebarView] = useState<'hosts' | 'files'>(loadSidebarView)
  const [filesDock, setFilesDock] = useState<'left' | 'right'>(loadFilesDock)
  const filesDockRef = useRef(filesDock)
  filesDockRef.current = filesDock
  const [filesVisible, setFilesVisible] = useState(false)
  const [resizingSidebar, setResizingSidebar] = useState(false)
  const sidebarDragRef = useRef<{ startX: number; startWidth: number } | null>(null)
  const sidebarWidthRef = useRef(sidebarWidth)
  sidebarWidthRef.current = sidebarWidth
  const dragFrameRef = useRef(0)
  const pendingWidthRef = useRef<number | null>(null)

  useEffect(
    () => () => {
      cancelAnimationFrame(dragFrameRef.current)
    },
    [],
  )

  const chooseSidebarView = useCallback((view: 'hosts' | 'files') => {
    setSidebarView(view)
    try {
      localStorage.setItem(SIDEBAR_VIEW_STORAGE, view)
    } catch {
      // Ignore storage errors.
    }
  }, [])

  const toggleFilesDock = useCallback(() => {
    const next: 'left' | 'right' = filesDockRef.current === 'left' ? 'right' : 'left'
    filesDockRef.current = next
    setFilesDock(next)
    try {
      localStorage.setItem(FILES_DOCK_STORAGE, next)
    } catch {
      // Ignore storage errors.
    }
    if (next === 'right') {
      setFilesVisible(true)
      chooseSidebarView('hosts')
    } else {
      setFilesVisible(false)
      setSidebar(true)
      chooseSidebarView('files')
    }
  }, [chooseSidebarView])

  const startSidebarResize = useCallback((event: ReactPointerEvent<HTMLDivElement>) => {
    if (event.button !== 0) return
    event.preventDefault()
    event.stopPropagation()
    event.currentTarget.setPointerCapture(event.pointerId)
    sidebarDragRef.current = { startX: event.clientX, startWidth: sidebarWidthRef.current }
    setResizingSidebar(true)
  }, [])

  const moveSidebarResize = useCallback((event: ReactPointerEvent<HTMLDivElement>) => {
    const drag = sidebarDragRef.current
    if (!drag) return
    pendingWidthRef.current = clampSidebarWidth(drag.startWidth + (event.clientX - drag.startX))
    if (dragFrameRef.current !== 0) return
    dragFrameRef.current = requestAnimationFrame(() => {
      dragFrameRef.current = 0
      if (pendingWidthRef.current !== null) {
        setSidebarWidth(pendingWidthRef.current)
      }
    })
  }, [])

  const endSidebarResize = useCallback((event: ReactPointerEvent<HTMLDivElement>) => {
    if (!sidebarDragRef.current) return
    sidebarDragRef.current = null
    cancelAnimationFrame(dragFrameRef.current)
    dragFrameRef.current = 0
    const finalWidth = pendingWidthRef.current ?? sidebarWidthRef.current
    pendingWidthRef.current = null
    setSidebarWidth(finalWidth)
    sidebarWidthRef.current = finalWidth
    setResizingSidebar(false)
    if (event.currentTarget.hasPointerCapture(event.pointerId)) {
      event.currentTarget.releasePointerCapture(event.pointerId)
    }
    try {
      localStorage.setItem(SIDEBAR_WIDTH_STORAGE, String(finalWidth))
    } catch {
      // Ignore storage errors.
    }
  }, [])

  const resetSidebarWidth = useCallback(() => {
    setSidebarWidth(DEFAULT_SIDEBAR_WIDTH)
    sidebarWidthRef.current = DEFAULT_SIDEBAR_WIDTH
    try {
      localStorage.setItem(SIDEBAR_WIDTH_STORAGE, String(DEFAULT_SIDEBAR_WIDTH))
    } catch {
      // Ignore storage errors.
    }
  }, [])

  return {
    sidebar,
    setSidebar,
    sidebarWidth,
    sidebarView,
    chooseSidebarView,
    filesDock,
    toggleFilesDock,
    filesVisible,
    setFilesVisible,
    resizingSidebar,
    startSidebarResize,
    moveSidebarResize,
    endSidebarResize,
    resetSidebarWidth,
  }
}
