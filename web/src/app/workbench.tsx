import {
  lazy,
  Suspense,
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type CSSProperties,
  type KeyboardEvent as ReactKeyboardEvent,
  type PointerEvent as ReactPointerEvent,
} from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import {
  ArrowDownToLine,
  Columns2,
  Command,
  Files,
  Grid2x2,
  Keyboard,
  LoaderCircle,
  Lock,
  Megaphone,
  Moon,
  PanelLeftClose,
  PanelLeftOpen,
  Plus,
  RotateCcw,
  Rows2,
  Search,
  Server,
  Settings2,
  Square,
  Sun,
  Terminal,
  Unlock,
  X,
} from 'lucide-react'
import { api, messageOf } from '../shared/api/client'
import type {
  Attempt,
  AuthState,
  HostProfile,
  LaunchResult,
  Preferences,
  QuickConnectTarget,
  TerminalInfo,
  Workspace,
  WorkspaceForward,
  WorkspaceProject,
} from '../shared/api/types'
import { useNotice } from '../shared/ui/notices'
import { actionFor, bindings, describe, type ActionID } from '../shared/lib/keybindings'
import {
  enterFullscreenKeyboardLock,
  exitFullscreenKeyboardLock,
  supportsKeyboardLock,
} from '../shared/lib/keyboard-lock'
import { formatInsertedPath, openInVSCode } from '../shared/lib/remote-path'
import { parentPath } from '../shared/lib/format'
import {
  isProjectPinned,
  latestProjectPath,
  projectDisplayName,
  projectsForHost,
  recordProjectVisit,
  removeProject,
  shellCdCommand,
  toggleProjectPin,
} from '../shared/lib/projects'
import {
  isPersistableForwardHost,
  recordSavedForward,
  removeSavedForward,
  savedForwardsForHost,
} from '../shared/lib/saved-forwards'
import type { UploadItem } from '../shared/lib/upload-items'
import { HostSidebar } from '../features/hosts/host-sidebar'
import {
  isLocalHost,
  localHostProfile,
  quickTargetToProfile,
  sshConfigToProfile,
} from '../features/hosts/host-helpers'
import { useAttempt } from '../features/connect/use-attempt'
import { TerminalController } from '../features/terminal/controller/terminal-controller'
import {
  applyHibernationSweep,
  HIBERNATION_CHECK_INTERVAL_MS,
  HIBERNATION_IDLE_MS,
  HOT_TERMINAL_LIMIT,
  selectHotRestoreKeys,
  tabTerminalInfo,
  wakeHibernatedTabs,
} from '../features/terminal/controller/hibernation'
import { TerminalPane } from '../features/terminal/ui/terminal-pane'
import { FilePanel } from '../features/files/file-panel'
import { clearTerminalPrefetchTracking } from '../features/files/file-prefetch'
import { invalidateDirectoryPaths } from '../features/files/use-file-sync'
import { useTransfers } from '../features/transfers/use-transfers'
import { useDownloads } from '../features/transfers/use-downloads'
import { TunnelBadgeButton } from '../features/tunnels/tunnel-badge-button'
import type { CommandTarget } from '../features/snippets/snippet-panel'
import { commandLines, terminalInput } from '../features/snippets/commands'
import type { PaletteItem } from '../features/palette/palette-items'
import type { PeekRequest } from '../features/peek/quick-peek-modal'
import type { SettingsSection } from '../features/settings/settings-dialog'
import { WelcomePage } from '../features/workspace/welcome-page'
import { TabStrip } from '../features/workspace/tab-strip'
import { PaneGrid } from '../features/workspace/pane-grid'
import { useSidebarLayout } from '../features/workspace/use-sidebar-layout'
import {
  nextIndex,
  placeTab,
  removeTab,
  resizeSlots,
  type Slots,
  type Split,
} from '../features/workspace/layout'

const HostDialog = lazy(() =>
  import('../features/hosts/host-dialog').then((mod) => ({ default: mod.HostDialog })),
)
const ConnectionDialog = lazy(() =>
  import('../features/connect/connection-dialog').then((mod) => ({ default: mod.ConnectionDialog })),
)
const EditorPanel = lazy(() =>
  import('../features/editor/editor-panel').then((mod) => ({ default: mod.EditorPanel })),
)
const TransferDrawer = lazy(() =>
  import('../features/transfers/transfer-drawer').then((mod) => ({ default: mod.TransferDrawer })),
)
const UploadDialog = lazy(() =>
  import('../features/transfers/upload-dialog').then((mod) => ({ default: mod.UploadDialog })),
)
const TunnelDrawer = lazy(() =>
  import('../features/tunnels/tunnel-drawer').then((mod) => ({ default: mod.TunnelDrawer })),
)
const SnippetPanel = lazy(() =>
  import('../features/snippets/snippet-panel').then((mod) => ({ default: mod.SnippetPanel })),
)
const ImportDialog = lazy(() =>
  import('../features/imports/import-dialog').then((mod) => ({ default: mod.ImportDialog })),
)
const CommandPalette = lazy(() =>
  import('../features/palette/command-palette').then((mod) => ({ default: mod.CommandPalette })),
)
const QuickPeekModal = lazy(() =>
  import('../features/peek/quick-peek-modal').then((mod) => ({ default: mod.QuickPeekModal })),
)
const SettingsDialog = lazy(() =>
  import('../features/settings/settings-dialog').then((mod) => ({ default: mod.SettingsDialog })),
)

interface Session {
  info: TerminalInfo
  controller: TerminalController
}
/** A tab is a host slot in the workspace; it may have no live session after a reload or while hibernated. */
interface Tab {
  key: string
  host: HostProfile
  session?: Session
  hibernatedInfo?: TerminalInfo
  hibernated?: boolean
  lastActiveAt: number
}
type EditorTarget = { terminalID: string; path: string }
type Connecting = {
  host: HostProfile
  replaceKey?: string
  quickConnect?: QuickConnectTarget
  initialAttempt?: Attempt
  initialError?: string
  initialErrorDetail?: Attempt['error']
  promptMode?: 'password' | 'passphrase'
}

const defaultPreferences: Preferences = {
  fontSize: 14,
  scrollback: 5000,
  cursorStyle: 'bar',
  keybindings: {},
}

const SIDEBAR_WIDTH_STORAGE = 'sshw.sidebarWidth.v1'
const SIDEBAR_MIN_WIDTH = 200
const SIDEBAR_MAX_WIDTH = 560
const SIDEBAR_DEFAULT_WIDTH = 280
const SIDEBAR_KEY_STEP = 16
const SIDEBAR_KEY_LARGE_STEP = 64
const EDITOR_SPLIT_MIN = 22
const EDITOR_SPLIT_MAX = 78
const EDITOR_SPLIT_DEFAULT = 50
const EDITOR_SPLIT_KEY_STEP = 2
const EDITOR_SPLIT_KEY_LARGE_STEP = 10

function clampSidebarWidth(width: number): number {
  return Math.round(Math.min(SIDEBAR_MAX_WIDTH, Math.max(SIDEBAR_MIN_WIDTH, width)))
}

function clampEditorSplitRatio(ratio: number): number {
  return Math.min(EDITOR_SPLIT_MAX, Math.max(EDITOR_SPLIT_MIN, ratio))
}

function persistSidebarWidth(width: number) {
  try {
    localStorage.setItem(SIDEBAR_WIDTH_STORAGE, String(width))
  } catch {
    // Ignore storage quota/privacy failures.
  }
}

const TAB_SESSION_STORAGE = 'sshw.tabSessions.v1'

function loadTabSessions(): { hostId: string; terminalId: string }[] {
  try {
    const raw = localStorage.getItem(TAB_SESSION_STORAGE)
    if (!raw) return []
    const parsed: unknown = JSON.parse(raw)
    if (!Array.isArray(parsed)) return []
    return parsed.filter(
      (item): item is { hostId: string; terminalId: string } =>
        typeof item === 'object' &&
        item !== null &&
        typeof item.hostId === 'string' &&
        typeof item.terminalId === 'string',
    )
  } catch {
    return []
  }
}

function saveTabSessions(tabs: Tab[]) {
  try {
    const entries = tabs.flatMap((tab) => {
      const info = tabTerminalInfo(tab)
      return info ? [{ hostId: tab.host.id, terminalId: info.id }] : []
    })
    localStorage.setItem(TAB_SESSION_STORAGE, JSON.stringify(entries))
  } catch {
    // Ignore storage quota/privacy failures.
  }
}

const splitIcons: [Split, string, typeof Square][] = [
  ['single', '单屏', Square],
  ['columns', '左右分屏', Columns2],
  ['rows', '上下分屏', Rows2],
  ['grid', '四宫格', Grid2x2],
]

export function Workbench({
  auth,
  theme,
  toggleTheme,
  onLogout,
}: {
  auth: AuthState
  theme: 'dark' | 'light'
  toggleTheme: () => void
  onLogout: () => void
}) {
  const [tabs, setTabs] = useState<Tab[]>([])
  const [split, setSplit] = useState<Split>('single')
  const [slots, setSlots] = useState<Slots>([null])
  const [focusedSlot, setFocusedSlot] = useState(0)
  const [sizes, setSizes] = useState<number[]>([])
  const [preferences, setPreferences] = useState<Preferences>(defaultPreferences)
  const [projects, setProjects] = useState<WorkspaceProject[]>([])
  const [savedForwards, setSavedForwards] = useState<WorkspaceForward[]>([])
  const savedForwardsRef = useRef<WorkspaceForward[]>([])
  savedForwardsRef.current = savedForwards
  const pendingProjectRef = useRef<{ hostId: string; path: string } | null>(null)
  const directConnectSeqRef = useRef(0)
  const [restored, setRestored] = useState(false)
  const [query, setQuery] = useState('')
  const {
    sidebar,
    setSidebar,
    sidebarWidth: initialSidebarWidth,
    sidebarView,
    chooseSidebarView,
    filesDock,
    toggleFilesDock,
    filesVisible,
    setFilesVisible,
  } = useSidebarLayout()
  const [sidebarWidth, setSidebarWidth] = useState(initialSidebarWidth)
  const sidebarWidthRef = useRef(sidebarWidth)
  sidebarWidthRef.current = sidebarWidth
  const [resizingSidebar, setResizingSidebar] = useState(false)
  const sidebarDragRef = useRef<{ startX: number; startWidth: number } | null>(null)
  const sidebarResizeFrameRef = useRef<number | null>(null)
  const pendingSidebarWidthRef = useRef<number | null>(null)
  const [hostDialog, setHostDialog] = useState<HostProfile | 'new' | null>(null)
  const [connecting, setConnecting] = useState<Connecting | null>(null)
  const [quickConnecting, setQuickConnecting] = useState<string | null>(null)
  const [editor, setEditor] = useState<EditorTarget | null>(null)
  const [editorLayout, setEditorLayout] = useState<'split' | 'full'>('split')
  const [editorSplitRatio, setEditorSplitRatio] = useState(EDITOR_SPLIT_DEFAULT)
  const [resizingEditor, setResizingEditor] = useState(false)
  const editorSplitRef = useRef<{ startX: number; startRatio: number; width: number } | null>(null)
  const editorResizeFrameRef = useRef<number | null>(null)
  const pendingEditorSplitRatioRef = useRef<number | null>(null)
  const sessionWorkspaceRef = useRef<HTMLDivElement>(null)
  const [settings, setSettings] = useState<SettingsSection | null>(null)
  const [importing, setImporting] = useState(false)
  const [drawer, setDrawer] = useState<'transfers' | 'tunnels' | null>(null)
  const [commands, setCommands] = useState<'snippets' | 'broadcast' | null>(null)
  const [paletteOpen, setPaletteOpen] = useState(false)
  const [peekTarget, setPeekTarget] = useState<PeekRequest | null>(null)
  const [fileReveal, setFileReveal] = useState<{
    terminalID: string
    path: string
    serial: number
  } | null>(null)
  const [zoomedSlot, setZoomedSlot] = useState<number | null>(null)
  const [passthrough, setPassthrough] = useState(false)
  const [keyboardLocked, setKeyboardLocked] = useState(false)
  const [searchRequest, setSearchRequest] = useState(0)
  const keyboardLockSupported = useMemo(() => supportsKeyboardLock(), [])
  const passthroughRef = useRef(passthrough)
  passthroughRef.current = passthrough
  const [directories, setDirectories] = useState<Record<string, string>>({})
  const [cwd, setCwd] = useState<Record<string, { path: string; at: number }>>({})
  const [terminalActivity, setTerminalActivity] = useState(0)
  const filesPanelActiveRef = useRef(false)
  const activeTerminalIDRef = useRef<string | undefined>(undefined)
  const directoriesRef = useRef(directories)
  directoriesRef.current = directories
  // cwdRef always holds the latest OSC 7 timestamp without getting clobbered by
  // throttled React state on re-render; cwdSyncedRef tracks the last commit to
  // React state so repeated same-directory prompts refresh at most every 30s.
  const cwdRef = useRef<Record<string, { path: string; at: number }>>({})
  const cwdSyncedRef = useRef<Record<string, { path: string; at: number }>>({})
  const [upload, setUpload] = useState<{
    tab: Tab
    items: UploadItem[]
    directory: string
    fromShell: boolean
  } | null>(null)
  const editorDirty = useRef(false)
  const directAttempt = useAttempt()
  const notice = useNotice()
  const transfers = useTransfers()
  const downloads = useDownloads({
    onError: (task, errorMessage) => {
      const actionLabel = task.kind === 'archive' ? '打包下载' : '下载'
      notice(`${actionLabel} ${task.name} 失败：${errorMessage}`)
    },
  })
  const queries = useQueryClient()
  const hostsQuery = useQuery({ queryKey: ['hosts'], queryFn: api.hosts })
  const sshConfigQuery = useQuery({
    queryKey: ['sshConfigHosts'],
    queryFn: api.sshConfigHosts,
    enabled: !!auth.capabilities?.localFiles,
    staleTime: 30000,
  })
  const workspaceQuery = useQuery({
    queryKey: ['workspace'],
    queryFn: api.workspace,
    staleTime: Infinity,
  })
  const snippetsQuery = useQuery({ queryKey: ['snippets'], queryFn: api.snippets })
  const retained = useQuery({
    queryKey: ['retained'],
    queryFn: api.terminals,
    staleTime: Infinity,
    refetchOnWindowFocus: false,
  })
  const hosts = useMemo(() => hostsQuery.data ?? [], [hostsQuery.data])
  const sshConfigHosts = useMemo(
    () => sshConfigQuery.data?.hosts ?? [],
    [sshConfigQuery.data],
  )
  const sshProfiles = useMemo(
    () => sshConfigHosts.map(sshConfigToProfile),
    [sshConfigHosts],
  )
  const localTerminalEnabled = !!auth.capabilities?.localTerminal
  const localProfile = useMemo(() => localHostProfile(), [])
  const currentBindings = useMemo(
    () => bindings(preferences.keybindings),
    [preferences.keybindings],
  )
  const bindingsRef = useRef(currentBindings)
  bindingsRef.current = currentBindings
  const focusedKey = slots[focusedSlot] ?? null
  const active = tabs.find((tab) => tab.key === focusedKey)
  const activeSession = active?.session
  const tabsRef = useRef(tabs)
  tabsRef.current = tabs
  const slotsRef = useRef(slots)
  slotsRef.current = slots
  const focusedSlotRef = useRef(focusedSlot)
  focusedSlotRef.current = focusedSlot
  const editorRef = useRef(editor)
  editorRef.current = editor
  const editorLayoutRef = useRef(editorLayout)
  editorLayoutRef.current = editorLayout
  const filesDockRef = useRef(filesDock)
  filesDockRef.current = filesDock
  const anyModalOpenRef = useRef(false)
  anyModalOpenRef.current = Boolean(
    hostDialog ||
      connecting ||
      upload ||
      commands ||
      importing ||
      peekTarget ||
      paletteOpen ||
      settings,
  )
  const focusRafIdRef = useRef<number | null>(null)
  const closingTabKeysRef = useRef<Set<string>>(new Set())
  const transfersRef = useRef(transfers.transfers)
  transfersRef.current = transfers.transfers
  const uploadRef = useRef(upload)
  uploadRef.current = upload
  const broadcastTargetsRef = useRef<ReadonlySet<string>>(new Set())

  const terminalOptions = useMemo(
    () => ({
      fontSize: preferences.fontSize,
      scrollback: preferences.scrollback,
      cursorStyle: preferences.cursorStyle,
      macOptionIsMeta: preferences.macOptionIsMeta ?? true,
      metaCSendsInterrupt: !!preferences.metaCSendsInterrupt,
    }),
    [
      preferences.fontSize,
      preferences.scrollback,
      preferences.cursorStyle,
      preferences.macOptionIsMeta,
      preferences.metaCSendsInterrupt,
    ],
  )

  useEffect(() => {
    const onFullscreen = () => {
      if (!document.fullscreenElement) setKeyboardLocked(false)
    }
    document.addEventListener('fullscreenchange', onFullscreen)
    return () => document.removeEventListener('fullscreenchange', onFullscreen)
  }, [])

  const scheduleTerminalFocus = useCallback(() => {
    if (focusRafIdRef.current !== null) {
      cancelAnimationFrame(focusRafIdRef.current)
      focusRafIdRef.current = null
    }
    focusRafIdRef.current = requestAnimationFrame(() => {
      focusRafIdRef.current = null
      if (document.querySelector('dialog[open]')) return
      if (anyModalOpenRef.current) return
      if (editorRef.current && editorLayoutRef.current === 'full') return
      const key = slotsRef.current[focusedSlotRef.current] ?? null
      const tab = key ? tabsRef.current.find((candidate) => candidate.key === key) : undefined
      tab?.session?.controller.focus()
    })
  }, [])

  useEffect(
    () => () => {
      if (focusRafIdRef.current !== null) {
        cancelAnimationFrame(focusRafIdRef.current)
        focusRafIdRef.current = null
      }
      if (sidebarResizeFrameRef.current !== null) {
        cancelAnimationFrame(sidebarResizeFrameRef.current)
        sidebarResizeFrameRef.current = null
      }
      if (editorResizeFrameRef.current !== null) {
        cancelAnimationFrame(editorResizeFrameRef.current)
        editorResizeFrameRef.current = null
      }
      for (const tab of tabsRef.current) tab.session?.controller.dispose()
    },
    [],
  )

  function applySidebarWidth(width: number) {
    const clamped = clampSidebarWidth(width)
    sidebarWidthRef.current = clamped
    setSidebarWidth(clamped)
  }

  function startSidebarResize(event: ReactPointerEvent<HTMLDivElement>) {
    if (event.button !== 0) return
    event.preventDefault()
    event.stopPropagation()
    event.currentTarget.setPointerCapture(event.pointerId)
    sidebarDragRef.current = { startX: event.clientX, startWidth: sidebarWidthRef.current }
    setResizingSidebar(true)
  }

  function moveSidebarResize(event: ReactPointerEvent<HTMLDivElement>) {
    const drag = sidebarDragRef.current
    if (!drag) return
    pendingSidebarWidthRef.current = clampSidebarWidth(
      drag.startWidth + (event.clientX - drag.startX),
    )
    if (sidebarResizeFrameRef.current !== null) return
    sidebarResizeFrameRef.current = requestAnimationFrame(() => {
      sidebarResizeFrameRef.current = null
      if (pendingSidebarWidthRef.current !== null) {
        setSidebarWidth(pendingSidebarWidthRef.current)
      }
    })
  }

  function endSidebarResize(event: ReactPointerEvent<HTMLDivElement>) {
    if (!sidebarDragRef.current) return
    sidebarDragRef.current = null
    if (sidebarResizeFrameRef.current !== null) {
      cancelAnimationFrame(sidebarResizeFrameRef.current)
      sidebarResizeFrameRef.current = null
    }
    const finalWidth = pendingSidebarWidthRef.current ?? sidebarWidthRef.current
    pendingSidebarWidthRef.current = null
    applySidebarWidth(finalWidth)
    setResizingSidebar(false)
    if (event.currentTarget.hasPointerCapture(event.pointerId)) {
      event.currentTarget.releasePointerCapture(event.pointerId)
    }
    persistSidebarWidth(sidebarWidthRef.current)
  }

  function resetSidebarWidth() {
    applySidebarWidth(SIDEBAR_DEFAULT_WIDTH)
    persistSidebarWidth(sidebarWidthRef.current)
  }

  function handleSidebarResizerKeyDown(event: ReactKeyboardEvent<HTMLDivElement>) {
    if (event.key !== 'ArrowLeft' && event.key !== 'ArrowRight') return
    event.preventDefault()
    const step = event.shiftKey ? SIDEBAR_KEY_LARGE_STEP : SIDEBAR_KEY_STEP
    applySidebarWidth(sidebarWidthRef.current + (event.key === 'ArrowRight' ? step : -step))
    persistSidebarWidth(sidebarWidthRef.current)
  }

  function applyEditorSplitRatio(ratio: number) {
    setEditorSplitRatio(clampEditorSplitRatio(ratio))
  }

  function endEditorResize() {
    if (!editorSplitRef.current) return
    editorSplitRef.current = null
    if (editorResizeFrameRef.current !== null) {
      cancelAnimationFrame(editorResizeFrameRef.current)
      editorResizeFrameRef.current = null
    }
    const pending = pendingEditorSplitRatioRef.current
    pendingEditorSplitRatioRef.current = null
    if (pending !== null) applyEditorSplitRatio(pending)
    setResizingEditor(false)
  }

  function handleEditorResizerKeyDown(event: ReactKeyboardEvent<HTMLDivElement>) {
    if (event.key !== 'ArrowLeft' && event.key !== 'ArrowRight') return
    event.preventDefault()
    const step = event.shiftKey ? EDITOR_SPLIT_KEY_LARGE_STEP : EDITOR_SPLIT_KEY_STEP
    setEditorSplitRatio((current) =>
      clampEditorSplitRatio(current + (event.key === 'ArrowRight' ? step : -step)),
    )
  }

  // Apply theme/option updates only when theme or terminalOptions actually
  // change (new sessions already receive the latest values on construction),
  // avoiding spurious resizes on every tab add/remove/reorder.
  useEffect(() => {
    for (const tab of tabsRef.current) tab.session?.controller.setTheme(theme)
  }, [theme])
  useEffect(() => {
    for (const tab of tabsRef.current) tab.session?.controller.setOptions(terminalOptions)
  }, [terminalOptions])

  // Keep tab labels and markers in sync with edited host profiles.
  useEffect(() => {
    if (!hostsQuery.data) return
    const latest = new Map(hostsQuery.data.map((host) => [host.id, host]))
    setTabs((current) => {
      let changed = false
      const next = current.map((tab) => {
        const host = latest.get(tab.host.id)
        if (!host || host === tab.host) return tab
        changed = true
        return { ...tab, host }
      })
      return changed ? next : current
    })
  }, [hostsQuery.data])

  // Restore the saved layout once and re-attach live detached sessions from the
  // backend VT screen instead of dropping users onto blank placeholders.
  useEffect(() => {
    if (
      restored ||
      !workspaceQuery.data ||
      !hostsQuery.data ||
      (auth.capabilities?.localFiles && sshConfigQuery.isPending) ||
      (retained.isPending && !retained.isError)
    )
      return
    const workspace = workspaceQuery.data
    setPreferences({ ...defaultPreferences, ...workspace.preferences })
    setProjects(workspace.projects ?? [])
    const initialForwards = workspace.forwards ?? []
    savedForwardsRef.current = initialForwards
    setSavedForwards(initialForwards)
    if (workspace.preferences.passthroughDefault) setPassthrough(true)
    const known = new Map<string, HostProfile>([
      ...(localTerminalEnabled ? [[localProfile.id, localProfile] as const] : []),
      ...sshProfiles.map((host) => [host.id, host] as const),
      ...hostsQuery.data.map((host) => [host.id, host] as const),
    ])
    const available = (retained.data ?? []).filter(
      (session) => !session.attached && session.status !== 'closed',
    )
    const usedSessionIDs = new Set<string>()
    const savedMappings = loadTabSessions()
    const usedSavedIndices = new Set<number>()
    const takeByID = (terminalId: string) => {
      const found = available.find(
        (candidate) => candidate.id === terminalId && !usedSessionIDs.has(candidate.id),
      )
      if (found) usedSessionIDs.add(found.id)
      return found
    }
    const takeByHost = (hostId: string) => {
      const found = available.find(
        (candidate) => candidate.hostId === hostId && !usedSessionIDs.has(candidate.id),
      )
      if (found) usedSessionIDs.add(found.id)
      return found
    }
    const pendingTabs: { key: string; host: HostProfile; match?: TerminalInfo }[] = []
    for (const savedTab of workspace.layout.tabs) {
      const host = known.get(savedTab.hostId)
      if (!host) continue
      const key = crypto.randomUUID()
      let match: TerminalInfo | undefined
      const mappingIndex = savedMappings.findIndex(
        (entry, index) => !usedSavedIndices.has(index) && entry.hostId === savedTab.hostId,
      )
      if (mappingIndex >= 0) {
        usedSavedIndices.add(mappingIndex)
        match = takeByID(savedMappings[mappingIndex].terminalId)
      }
      if (!match) match = takeByHost(savedTab.hostId)
      pendingTabs.push({ key, host, match })
    }
    const nextSplit = workspace.layout.split
    const initialSlots = resizeSlots(
      [],
      nextSplit,
      pendingTabs.map((tab) => tab.key),
      null,
    )
    const hotKeys = selectHotRestoreKeys(
      pendingTabs.map((tab) => ({ key: tab.key, hasMatch: Boolean(tab.match) })),
      new Set(initialSlots.filter((key): key is string => Boolean(key))),
      HOT_TERMINAL_LIMIT,
    )
    const now = Date.now()
    const restoredTabs: Tab[] = pendingTabs.map(({ key, host, match }) => {
      if (!match) return { key, host, session: undefined, lastActiveAt: now }
      if (hotKeys.has(key)) {
        return {
          key,
          host,
          session: sessionForRef.current(match, host, key, true),
          lastActiveAt: now,
        }
      }
      return {
        key,
        host,
        session: undefined,
        hibernatedInfo: match,
        hibernated: true,
        lastActiveAt: now,
      }
    })
    setTabs(restoredTabs)
    setSplit(nextSplit)
    setSizes(workspace.layout.sizes)
    setSlots(initialSlots)
    setFocusedSlot(0)
    setRestored(true)
  }, [
    restored,
    workspaceQuery.data,
    hostsQuery.data,
    sshConfigQuery.isPending,
    sshProfiles,
    retained.data,
    retained.isPending,
    retained.isError,
    auth.capabilities?.localFiles,
    localTerminalEnabled,
    localProfile,
  ])
  useEffect(() => {
    if (workspaceQuery.isError && !restored) setRestored(true)
  }, [workspaceQuery.isError, restored])

  const saveSeqRef = useRef(0)
  const latestWorkspaceRef = useRef<Workspace | null>(null)

  const persistWorkspace = useCallback(
    (workspace: Workspace, showError = false, options?: { keepalive?: boolean }) => {
      const seq = ++saveSeqRef.current
      void api
        .saveWorkspace(workspace, options)
        .then((saved) => {
          if (seq === saveSeqRef.current) queries.setQueryData(['workspace'], saved)
        })
        .catch((problem: unknown) => {
          if (showError) notice(`保存工作区失败：${messageOf(problem)}`)
        })
    },
    [queries, notice],
  )

  const buildWorkspace = useCallback(
    (
      nextProjects: WorkspaceProject[] = projects,
      nextForwards: WorkspaceForward[] = savedForwardsRef.current,
    ): Workspace => ({
      layout: {
        split,
        tabs: tabs
          .filter((tab) => !tab.host.id.startsWith('quick:'))
          .slice(0, 32)
          .map((tab) => ({ hostId: tab.host.id })),
        sizes,
      },
      preferences,
      projects: nextProjects,
      forwards: nextForwards,
    }),
    [split, tabs, sizes, preferences, projects],
  )

  // Persist the arrangement and tab-to-session ID mapping after changes settle.
  useEffect(() => {
    if (!restored) return
    saveTabSessions(tabs)
    const workspace = buildWorkspace(projects, savedForwards)
    latestWorkspaceRef.current = workspace
    const timer = window.setTimeout(() => persistWorkspace(workspace), 800)
    return () => clearTimeout(timer)
  }, [restored, tabs, projects, savedForwards, buildWorkspace, persistWorkspace])

  useEffect(() => {
    if (!restored) return
    const flush = () => {
      if (latestWorkspaceRef.current)
        persistWorkspace(latestWorkspaceRef.current, false, { keepalive: true })
    }
    window.addEventListener('pagehide', flush)
    return () => window.removeEventListener('pagehide', flush)
  }, [restored, persistWorkspace])

  const setDirty = useCallback((value: boolean) => {
    editorDirty.current = value
  }, [])
  function canCloseEditor() {
    return !editorDirty.current || window.confirm('编辑器有未保存的修改，确认放弃？')
  }
  function clearEditor() {
    editorDirty.current = false
    setEditor(null)
    setEditorLayout('split')
  }
  const wakeAndTouchTabs = useCallback((keys: Iterable<string>): Map<string, Session> => {
    const keySet = new Set(keys)
    if (keySet.size === 0) return new Map()
    const now = Date.now()
    // Create woken controllers outside setTabs so React StrictMode double-renders
    // never instantiate duplicate WebSockets or leak xterm instances.
    const { tabs: wokenSnapshot, wokenKeys } = wakeHibernatedTabs(
      tabsRef.current,
      keySet,
      now,
      (info, host, key, resume) => sessionForRef.current(info, host, key, resume),
    )
    const wokenByKey = new Map<string, Session>()
    for (const key of wokenKeys) {
      const wokenTab = wokenSnapshot.find((candidate) => candidate.key === key)
      if (wokenTab?.session) wokenByKey.set(key, wokenTab.session)
    }
    const needsTouch = tabsRef.current.some(
      (tab) => keySet.has(tab.key) && now - tab.lastActiveAt >= 1000,
    )
    if (wokenByKey.size === 0 && !needsTouch) return wokenByKey
    const applyUpdate = (list: Tab[]) =>
      list.map((tab) => {
        if (!keySet.has(tab.key)) return tab
        const woken = wokenByKey.get(tab.key)
        if (woken) {
          return {
            ...tab,
            session: woken,
            hibernatedInfo: undefined,
            hibernated: false,
            lastActiveAt: now,
          }
        }
        return { ...tab, lastActiveAt: now }
      })
    tabsRef.current = applyUpdate(tabsRef.current)
    setTabs(applyUpdate)
    return wokenByKey
  }, [])

  const handleBroadcastTargetsChange = useCallback(
    (selected: ReadonlySet<string>) => {
      broadcastTargetsRef.current = selected
      if (selected.size === 0) return
      const keysToWake: string[] = []
      for (const tab of tabsRef.current) {
        if (
          tab.hibernated &&
          tab.hibernatedInfo &&
          !tab.session &&
          selected.has(tab.hibernatedInfo.id)
        ) {
          keysToWake.push(tab.key)
        }
      }
      if (keysToWake.length > 0) {
        wakeAndTouchTabs(keysToWake)
      }
      // Open WebSockets for selected background broadcast targets (woken or
      // unmounted) so they become ready without requiring a visible pane mount.
      for (const tab of tabsRef.current) {
        if (tab.session && selected.has(tab.session.info.id)) {
          tab.session.controller.ensureConnected()
        }
      }
    },
    [wakeAndTouchTabs],
  )

  useEffect(() => {
    if (!commands) broadcastTargetsRef.current = new Set()
  }, [commands])

  // Ensure any hibernated tab that enters a visible split slot is immediately
  // woken via backend VT snapshot resume.
  useEffect(() => {
    const visibleKeys = slots.filter((key): key is string => Boolean(key))
    const hasHibernatedVisible = visibleKeys.some((key) => {
      const tab = tabs.find((candidate) => candidate.key === key)
      return Boolean(tab?.hibernated && tab.hibernatedInfo && !tab.session)
    })
    if (hasHibernatedVisible) {
      wakeAndTouchTabs(visibleKeys)
    }
  }, [slots, tabs, wakeAndTouchTabs])

  // Periodically hibernate idle background tabs outside the hot window by
  // disposing only their frontend TerminalController (never closing the remote PTY).
  useEffect(() => {
    const timer = window.setInterval(() => {
      const currentTabs = tabsRef.current
      if (currentTabs.length === 0) return
      const visibleKeys = new Set(slotsRef.current.filter((key): key is string => Boolean(key)))
      const uploadingTerminalIds = new Set<string>()
      for (const transfer of transfersRef.current) {
        if (transfer.status === 'queued' || transfer.status === 'uploading') {
          uploadingTerminalIds.add(transfer.terminalID)
        }
      }
      const pendingUploadId = uploadRef.current?.tab.session?.info.id
      if (pendingUploadId) uploadingTerminalIds.add(pendingUploadId)

      const { hibernatedKeys } = applyHibernationSweep(currentTabs, {
        now: Date.now(),
        visibleKeys,
        uploadingTerminalIds,
        broadcastTargetIds: broadcastTargetsRef.current,
        hotLimit: HOT_TERMINAL_LIMIT,
        idleMs: HIBERNATION_IDLE_MS,
      })
      if (hibernatedKeys.length === 0) return
      const disposedByKey = new Map<string, TerminalInfo>()
      for (const key of hibernatedKeys) {
        const tab = currentTabs.find((candidate) => candidate.key === key)
        if (tab?.session) disposedByKey.set(key, tab.session.info)
      }
      const applyHibernation = (list: Tab[]) =>
        list.map((tab) => {
          const info = disposedByKey.get(tab.key)
          if (!info || tab.session?.info.id !== info.id) return tab
          return {
            ...tab,
            session: undefined,
            hibernatedInfo: info,
            hibernated: true,
          }
        })
      tabsRef.current = applyHibernation(currentTabs)
      setTabs(applyHibernation)
    }, HIBERNATION_CHECK_INTERVAL_MS)
    return () => window.clearInterval(timer)
  }, [])

  function focusTab(key: string): boolean {
    if (editor && editorLayout === 'full') {
      if (!canCloseEditor()) return false
      clearEditor()
    }
    wakeAndTouchTabs([key])
    const placed = placeTab(slots, focusedSlot, key)
    setSlots(placed.slots)
    setFocusedSlot(placed.focusedSlot)
    if (zoomedSlot !== null) setZoomedSlot(placed.focusedSlot)
    return true
  }
  function changeSplit(next: Split) {
    setZoomedSlot(null)
    setSplit(next)
    const resized = resizeSlots(
      slots,
      next,
      tabs.map((tab) => tab.key),
      focusedKey,
    )
    wakeAndTouchTabs(resized.filter((key): key is string => Boolean(key)))
    setSlots(resized)
    setFocusedSlot(Math.max(0, resized.indexOf(focusedKey)))
    setSizes([])
  }

  function toggleZoom(slot = focusedSlot) {
    if (split === 'single') return
    setZoomedSlot((current) => (current === slot ? null : slot))
  }

  const toggleKeyboardLock = useCallback(async () => {
    if (keyboardLocked || document.fullscreenElement) {
      await exitFullscreenKeyboardLock()
      setKeyboardLocked(false)
      return
    }
    const ok = await enterFullscreenKeyboardLock()
    setKeyboardLocked(ok)
    notice(
      ok
        ? '已进入全屏键盘锁模式，按 Esc 或退出全屏可恢复。'
        : '当前浏览器环境不支持全屏键盘锁，可安装为 PWA 独立窗口使用。',
    )
  }, [keyboardLocked, notice])

  const isShortcut = useCallback((event: KeyboardEvent) => {
    const action = actionFor(event, bindingsRef.current)
    if (action === undefined) return false
    if (passthroughRef.current && action !== 'input.passthrough') return false
    return true
  }, [])

  function sessionFor(
    info: TerminalInfo,
    host: HostProfile,
    key: string,
    resume = false,
  ): Session {
    const controller = new TerminalController(
      info.id,
      host.hostname,
      {
        directory: (path) => {
          const now = Date.now()
          cwdRef.current[info.id] = { path, at: now }
          const synced = cwdSyncedRef.current[info.id]
          if (synced && synced.path === path && now - synced.at < 30_000) return
          cwdSyncedRef.current[info.id] = { path, at: now }
          setCwd((current) => ({ ...current, [info.id]: { path, at: now } }))
        },
        notice,
        shortcut: isShortcut,
        focused: () => {
          const slot = slotsRef.current.indexOf(key)
          if (slot >= 0) setFocusedSlot(slot)
          wakeAndTouchTabs([key])
        },
        openPath: (target) => {
          const base =
            cwdRef.current[info.id]?.path ?? directoriesRef.current[info.id] ?? undefined
          setPeekTarget({
            terminalID: info.id,
            hostName: host.name,
            isLocal: isLocalHost(host),
            path: target.path,
            base,
            alt: target.alt,
            line: target.line,
          })
        },
        commandSubmitted: () => {
          if (filesPanelActiveRef.current && activeTerminalIDRef.current === info.id) {
            setTerminalActivity((count) => count + 1)
          }
        },
      },
      theme,
      terminalOptions,
      resume,
    )
    return { info, controller }
  }
  const sessionForRef = useRef(sessionFor)
  sessionForRef.current = sessionFor

  async function restoreSavedForwards(host: HostProfile, terminalID: string, tabKey: string) {
    if (isLocalHost(host) || !isPersistableForwardHost(host.id)) return
    const saved = savedForwardsForHost(savedForwardsRef.current, host.id)
    if (saved.length === 0) return

    // Skip ports that are already actively forwarded on another open tab for this host
    // so opening a second shell doesn't spawn duplicate +1 shifted listeners.
    const siblingSessionIDs = new Set(
      tabsRef.current
        .filter((tab) => tab.key !== tabKey && tab.host.id === host.id && tabTerminalInfo(tab))
        .map((tab) => tabTerminalInfo(tab)!.id),
    )
    let toRestore = saved
    if (siblingSessionIDs.size > 0) {
      try {
        const liveForwards = await api.forwards()
        const activePorts = new Set(
          liveForwards
            .filter((item) => siblingSessionIDs.has(item.terminalId))
            .map((item) => item.remotePort),
        )
        toRestore = saved.filter((item) => !activePorts.has(item.remotePort))
      } catch {
        // Proceed with restoring all saved ports if the status lookup fails.
      }
    }
    if (toRestore.length === 0) return

    const results = await Promise.allSettled(
      toRestore.map((item) => api.createSessionForward(terminalID, item.remotePort)),
    )
    const restoredSummary: string[] = []
    const failedPorts: number[] = []
    results.forEach((outcome, index) => {
      const port = toRestore[index].remotePort
      if (outcome.status === 'fulfilled') {
        restoredSummary.push(`${port} → :${outcome.value.listenPort}`)
      } else {
        failedPorts.push(port)
      }
    })
    void queries.invalidateQueries({ queryKey: ['forwards'] })
    void queries.invalidateQueries({ queryKey: ['sessionPorts', terminalID] })
    if (restoredSummary.length > 0 && failedPorts.length === 0) {
      notice(`已自动恢复 ${restoredSummary.length} 个端口转发：${restoredSummary.join('，')}`)
    } else if (restoredSummary.length > 0) {
      notice(
        `已自动恢复 ${restoredSummary.length} 个端口转发：${restoredSummary.join('，')}；失败：${failedPorts.join('、')}`,
      )
    } else if (failedPorts.length > 0) {
      notice(`自动恢复端口转发失败：${failedPorts.join('、')}`)
    }
  }

  function rememberForward(terminalID: string, remotePort: number) {
    const tab = tabsRef.current.find((item) => tabTerminalInfo(item)?.id === terminalID)
    if (!tab || isLocalHost(tab.host) || !isPersistableForwardHost(tab.host.id)) return
    const next = recordSavedForward(savedForwardsRef.current, tab.host.id, remotePort)
    savedForwardsRef.current = next
    setSavedForwards(next)
    const ws = buildWorkspace(projects, next)
    latestWorkspaceRef.current = ws
    persistWorkspace(ws, true)
  }

  function forgetForward(terminalID: string, remotePort: number) {
    const tab = tabsRef.current.find((item) => tabTerminalInfo(item)?.id === terminalID)
    if (!tab || isLocalHost(tab.host) || !isPersistableForwardHost(tab.host.id)) return
    const next = removeSavedForward(savedForwardsRef.current, tab.host.id, remotePort)
    if (next.length === savedForwardsRef.current.length) return
    savedForwardsRef.current = next
    setSavedForwards(next)
    const ws = buildWorkspace(projects, next)
    latestWorkspaceRef.current = ws
    persistWorkspace(ws, true)
  }

  function clearSessionState(terminalID: string) {
    delete cwdRef.current[terminalID]
    delete cwdSyncedRef.current[terminalID]
    setDirectories((current) => {
      if (!(terminalID in current)) return current
      const next = { ...current }
      delete next[terminalID]
      return next
    })
    setCwd((current) => {
      if (!(terminalID in current)) return current
      const next = { ...current }
      delete next[terminalID]
      return next
    })
    setFileReveal((current) => (current?.terminalID === terminalID ? null : current))
    clearTerminalPrefetchTracking(terminalID)
    void queries.cancelQueries({ queryKey: ['files', terminalID] })
    queries.removeQueries({ queryKey: ['files', terminalID] })
    queries.removeQueries({ queryKey: ['git-status', terminalID] })
    queries.removeQueries({ queryKey: ['sessionPorts', terminalID] })
    queries.removeQueries({ queryKey: ['peek', terminalID] })
  }

  function completeConnection(host: HostProfile, replaceKey: string | undefined, result: LaunchResult) {
    if (!result.terminal) return
    const key = replaceKey ?? crypto.randomUUID()
    const session = sessionFor(result.terminal, host, key)
    const previousTab = tabsRef.current.find((tab) => tab.key === replaceKey)
    if (previousTab) {
      previousTab.session?.controller.dispose()
      const previousInfo = tabTerminalInfo(previousTab)
      if (previousInfo) {
        void api.closeTerminal(previousInfo.id).catch(() => undefined)
        if (previousInfo.id !== result.terminal.id) clearSessionState(previousInfo.id)
      }
    }
    const now = Date.now()
    setTabs((current) =>
      replaceKey && current.some((tab) => tab.key === replaceKey)
        ? current.map((tab) =>
            tab.key === replaceKey
              ? {
                  ...tab,
                  host,
                  session,
                  hibernatedInfo: undefined,
                  hibernated: false,
                  lastActiveAt: now,
                }
              : tab,
          )
        : [...current, { key, host, session, lastActiveAt: now }],
    )
    if (!(editorRef.current && editorLayoutRef.current === 'full')) {
      const placed = placeTab(slotsRef.current, focusedSlotRef.current, key)
      setSlots(placed.slots)
      setFocusedSlot(placed.focusedSlot)
    }
    setConnecting(null)
    if (!isLocalHost(host)) {
      const pendingProject = pendingProjectRef.current
      if (pendingProject && pendingProject.hostId === host.id) {
        pendingProjectRef.current = null
        setDirectories((previous) => ({ ...previous, [result.terminal!.id]: pendingProject.path }))
        setFileReveal((prev) => ({
          terminalID: result.terminal!.id,
          path: pendingProject.path,
          serial: (prev?.serial ?? 0) + 1,
        }))
        setProjects((previous) => recordProjectVisit(previous, host.id, pendingProject.path))
        scheduleAutoCd(session, pendingProject.path)
      }
      if (filesDockRef.current === 'left') {
        setSidebar(true)
        chooseSidebarView('files')
      } else {
        setFilesVisible(true)
      }
      void restoreSavedForwards(host, result.terminal.id, key)
    }
    void queries.invalidateQueries({ queryKey: ['hosts'] })
  }

  function connected(result: LaunchResult) {
    if (!connecting || !result.terminal) return
    completeConnection(connecting.host, connecting.replaceKey, result)
  }

  async function startDirectConnect(
    host: HostProfile,
    options?: { replaceKey?: string; quickConnect?: QuickConnectTarget },
  ) {
    const requiresExplicitInput =
      !isLocalHost(host) &&
      ((host.authMode === 'password' && !host.credentialId) ||
        (host.authMode === 'key' && !host.identityFile && !host.credentialId))
    if (requiresExplicitInput) {
      directConnectSeqRef.current++
      directAttempt.cancel()
      setQuickConnecting(null)
      setConnecting({ host, replaceKey: options?.replaceKey, quickConnect: options?.quickConnect })
      return
    }
    const seq = ++directConnectSeqRef.current
    setQuickConnecting(host.name)
    try {
      const final = await directAttempt.start(
        {
          purpose: 'terminal',
          hostId: options?.quickConnect ? undefined : host.id,
          quickConnect: options?.quickConnect,
          rows: 28,
          cols: 100,
          credentials: {},
          useSaved: !!host.credentialId,
        },
        { stopOnPrompt: true },
      )
      if (seq !== directConnectSeqRef.current) return
      setQuickConnecting(null)
      if (final.state === 'connected' && final.result) {
        if (final.result.warning) notice(final.result.warning)
        completeConnection(host, options?.replaceKey, final.result)
        return
      }
      if (final.state === 'prompt') {
        setConnecting({
          host,
          replaceKey: options?.replaceKey,
          quickConnect: options?.quickConnect,
          initialAttempt: final,
        })
        return
      }
      if (final.state === 'failed') {
        const code = final.error?.code
        setConnecting({
          host,
          replaceKey: options?.replaceKey,
          quickConnect: options?.quickConnect,
          promptMode:
            code === 'passphrase_required'
              ? 'passphrase'
              : code === 'password_required'
                ? 'password'
                : undefined,
          initialError: final.error?.message ?? '连接失败。',
          initialErrorDetail: final.error?.code === 'host_key_changed' ? final.error : undefined,
        })
      }
    } catch (problem) {
      if (seq !== directConnectSeqRef.current) return
      setQuickConnecting(null)
      if (problem instanceof DOMException && problem.name === 'AbortError') {
        pendingProjectRef.current = null
        return
      }
      setConnecting({
        host,
        replaceKey: options?.replaceKey,
        quickConnect: options?.quickConnect,
        initialError: messageOf(problem),
      })
    }
  }

  function handleQuickConnect(target: QuickConnectTarget) {
    const profile = quickTargetToProfile(target)
    void startDirectConnect(profile, { quickConnect: target })
  }

  function openLocalTerminal() {
    void startDirectConnect(localProfile)
  }

  async function closeTab(key: string) {
    if (closingTabKeysRef.current.has(key)) return
    const tab = tabsRef.current.find((candidate) => candidate.key === key)
    if (!tab) return
    const info = tabTerminalInfo(tab)
    if (info && (transfers.pending(info.id) || downloads.pending(info.id))) {
      notice('此会话仍有传输任务，请等待完成或在任务抽屉中取消后关闭。')
      return
    }
    if (info && editorRef.current?.terminalID === info.id && !canCloseEditor()) return
    closingTabKeysRef.current.add(key)
    try {
      if (info) {
        try {
          await api.closeTerminal(info.id)
        } catch (problem) {
          notice(messageOf(problem))
        }
        const latestTab = tabsRef.current.find((candidate) => candidate.key === key)
        tab.session?.controller.dispose()
        if (
          latestTab &&
          latestTab.session !== tab.session &&
          tabTerminalInfo(latestTab)?.id === info.id
        ) {
          latestTab.session?.controller.dispose()
        }
        clearSessionState(info.id)
        if (editorRef.current?.terminalID === info.id) clearEditor()
      }
      const latestTabs = tabsRef.current
      if (!latestTabs.some((candidate) => candidate.key === key)) return
      const order = latestTabs.map((candidate) => candidate.key)
      const nextSlots = removeTab(slotsRef.current, key, order)
      const nextTabs = latestTabs.filter((candidate) => candidate.key !== key)
      tabsRef.current = nextTabs
      slotsRef.current = nextSlots
      setTabs(nextTabs)
      setSlots(nextSlots)
      wakeAndTouchTabs(nextSlots.filter((candidate): candidate is string => Boolean(candidate)))
      setZoomedSlot(null)
    } finally {
      closingTabKeysRef.current.delete(key)
    }
  }

  function reorder(from: string, to: string) {
    setTabs((current) => {
      const next = [...current]
      const source = next.findIndex((tab) => tab.key === from)
      const target = next.findIndex((tab) => tab.key === to)
      if (source < 0 || target < 0) return current
      const [moved] = next.splice(source, 1)
      next.splice(target, 0, moved)
      return next
    })
  }

  function prepareUpload(tab: Tab, items: UploadItem[], directory?: string) {
    if (!items.length || !tab.session) return
    const report = cwdRef.current[tab.session.info.id] ?? cwd[tab.session.info.id]
    const fromShell = !directory && !!report && Date.now() - report.at < 5 * 60 * 1000
    setUpload({
      tab,
      items,
      directory: directory ?? (fromShell ? report.path : (directoriesRef.current[tab.session.info.id] ?? '')),
      fromShell,
    })
  }

  function updatePreferences(next: Preferences) {
    setPreferences({
      ...next,
      fontSize: Math.min(28, Math.max(10, next.fontSize)),
      scrollback: Math.min(50000, Math.max(500, next.scrollback)),
    })
  }

  function runAction(action: ActionID) {
    {
      const order = tabs.map((tab) => tab.key)
      switch (action) {
        case 'hosts.search':
          setSidebar(true)
          requestAnimationFrame(() => document.getElementById('host-search')?.focus())
          break
        case 'connect.quick':
          setHostDialog('new')
          break
        case 'palette.open':
          setPaletteOpen((open) => !open)
          break
        case 'pane.zoom':
          toggleZoom(focusedSlot)
          break
        case 'input.passthrough':
          setPassthrough((current) => {
            const next = !current
            notice(
              next
                ? '已开启直通模式：其余工作台快捷键直接交给终端内程序。'
                : '已退出直通模式：工作台快捷键已恢复。',
            )
            return next
          })
          break
        case 'tab.next':
        case 'tab.previous': {
          const index = nextIndex(
            order.length,
            order.indexOf(focusedKey ?? ''),
            action === 'tab.next' ? 1 : -1,
          )
          if (index >= 0) focusTab(order[index])
          break
        }
        case 'tab.close':
          if (focusedKey) void closeTab(focusedKey)
          break
        case 'pane.next': {
          const nextSlot = nextIndex(slots.length, focusedSlot, 1)
          setFocusedSlot(nextSlot)
          const nextKey = nextSlot >= 0 ? slots[nextSlot] : null
          if (nextKey) wakeAndTouchTabs([nextKey])
          break
        }
        case 'layout.single':
        case 'layout.columns':
        case 'layout.rows':
        case 'layout.grid':
          changeSplit(action.slice('layout.'.length) as Split)
          break
        case 'files.toggle':
          toggleFilesPanel()
          break
        case 'transfers.toggle':
          setDrawer((current) => (current === 'transfers' ? null : 'transfers'))
          break
        case 'tunnels.toggle':
          setDrawer((current) => (current === 'tunnels' ? null : 'tunnels'))
          break
        case 'terminal.search':
          setSearchRequest((count) => count + 1)
          break
        case 'snippets.open':
          setCommands('snippets')
          break
        case 'broadcast.open':
          setCommands('broadcast')
          break
        case 'font.larger':
        case 'font.smaller':
          setPreferences((current) => ({
            ...current,
            fontSize: Math.min(
              28,
              Math.max(10, current.fontSize + (action === 'font.larger' ? 1 : -1)),
            ),
          }))
          break
      }
    }
  }
  const runActionRef = useRef(runAction)
  runActionRef.current = runAction

  useEffect(() => {
    const listener = (event: KeyboardEvent) => {
      const target = event.target instanceof Element ? event.target : null
      const inTerminal = !!target?.closest('.xterm')
      const editing =
        !inTerminal &&
        !!target?.closest('input, textarea, select, [contenteditable], .monaco-editor')
      if (editing || document.querySelector('dialog[open]')) return
      const action = actionFor(event, bindingsRef.current)
      if (!action) return
      if (passthroughRef.current && action !== 'input.passthrough') return
      event.preventDefault()
      runActionRef.current(action)
    }
    window.addEventListener('keydown', listener)
    return () => window.removeEventListener('keydown', listener)
  }, [])

  function resumeOldSessions() {
    const existing = new Set(tabs.map((tab) => tabTerminalInfo(tab)?.id))
    const targets = (retained.data ?? []).filter(
      (session) => !existing.has(session.id) && !session.attached && session.status !== 'closed',
    )
    if (targets.length === 0) return
    const now = Date.now()
    const appended: Tab[] = targets.map((info) => {
      const host: HostProfile =
        hostByID.get(info.hostId) ??
        (info.hostId === localProfile.id
          ? localProfile
          : {
              id: info.hostId,
              name: info.name,
              hostname: info.name,
              port: 22,
              username: '',
              authMode: 'auto',
              group: '后台会话',
              color: 'teal',
              favorite: false,
              production: false,
              createdAt: info.createdAt,
              updatedAt: info.createdAt,
            })
      const key = crypto.randomUUID()
      return { key, host, session: sessionFor(info, host, key, true), lastActiveAt: now }
    })
    setTabs((current) => [...current, ...appended])
    const placed = placeTab(slotsRef.current, focusedSlot, appended[0].key)
    setSlots(placed.slots)
    setFocusedSlot(placed.focusedSlot)
  }

  async function closeRetained() {
    const live = new Set(tabs.map((tab) => tabTerminalInfo(tab)?.id))
    await Promise.all(
      (retained.data ?? [])
        .filter((session) => !live.has(session.id))
        .map((session) => api.closeTerminal(session.id).catch(() => undefined)),
    )
    await queries.invalidateQueries({ queryKey: ['retained'] })
  }
  const live = new Set(tabs.map((tab) => tabTerminalInfo(tab)?.id))
  const oldSessions = (retained.data ?? []).filter(
    (session) => !live.has(session.id) && !session.attached && session.status !== 'closed',
  )
  const pendingCount =
    transfers.transfers.filter((transfer) => ['queued', 'uploading'].includes(transfer.status))
      .length + downloads.pendingCount
  const connectedHosts = useMemo(
    () => new Set(tabs.filter((tab) => Boolean(tabTerminalInfo(tab))).map((tab) => tab.host.id)),
    [tabs],
  )
  const allKnownHosts = useMemo(() => [...sshProfiles, ...hosts], [sshProfiles, hosts])
  const hostByID = useMemo(
    () => new Map(allKnownHosts.map((host) => [host.id, host])),
    [allKnownHosts],
  )
  const commandTargets: CommandTarget[] = tabs.flatMap((tab) => {
    const info = tabTerminalInfo(tab)
    if (!info) return []
    const terminalId = info.id
    return [
      {
        id: terminalId,
        name: tab.host.name,
        address: isLocalHost(tab.host)
          ? 'localhost (本机)'
          : `${tab.host.username}@${tab.host.hostname}:${tab.host.port}`,
        production: !!tab.host.production,
        ready: () => {
          const current = tabsRef.current.find(
            (candidate) => tabTerminalInfo(candidate)?.id === terminalId,
          )
          return current?.session?.controller.ready() ?? false
        },
        send: (text: string) => {
          const current = tabsRef.current.find(
            (candidate) => tabTerminalInfo(candidate)?.id === terminalId,
          )
          return current?.session?.controller.sendText(text) ?? false
        },
        subscribe: (listener: () => void) => {
          const current = tabsRef.current.find(
            (candidate) => tabTerminalInfo(candidate)?.id === terminalId,
          )
          return current?.session?.controller.subscribe(listener) ?? (() => undefined)
        },
      },
    ]
  })
  const activeTarget = commandTargets.find((target) => target.id === activeSession?.info.id)

  const paneActionsRef = useRef<{
    toggleZoom: (slot: number) => void
    prepareUpload: (tab: Tab, items: UploadItem[]) => void
    insertPath: (sessionID: string, path: string) => void
    reconnect: (tab: Tab) => void
  }>({
    toggleZoom: () => undefined,
    prepareUpload: () => undefined,
    insertPath: () => undefined,
    reconnect: () => undefined,
  })
  paneActionsRef.current = {
    toggleZoom: (slot) => toggleZoom(slot),
    prepareUpload: (tab, items) => prepareUpload(tab, items),
    insertPath: (sessionID, path) => insertPathIntoTerminal(sessionID, path),
    reconnect: (tab) => void startDirectConnect(tab.host, { replaceKey: tab.key }),
  }

  const handlePaneFocus = useCallback(
    (slot: number) => {
      setFocusedSlot(slot)
      const key = slotsRef.current[slot]
      if (key) wakeAndTouchTabs([key])
    },
    [wakeAndTouchTabs],
  )
  const handlePaneToggleZoom = useCallback(
    (slot: number) => paneActionsRef.current.toggleZoom(slot),
    [],
  )
  const handlePaneDrop = useCallback((tabKey: string, items: UploadItem[]) => {
    const tab = tabsRef.current.find((candidate) => candidate.key === tabKey)
    if (tab) paneActionsRef.current.prepareUpload(tab, items)
  }, [])
  const handlePaneInsertPath = useCallback(
    (sessionID: string, path: string) => paneActionsRef.current.insertPath(sessionID, path),
    [],
  )
  const handlePaneReconnect = useCallback((tabKey: string) => {
    const tab = tabsRef.current.find((candidate) => candidate.key === tabKey)
    if (tab) paneActionsRef.current.reconnect(tab)
  }, [])

  function renderSlot(slot: number) {
    const key = slots[slot]
    const tab = tabs.find((candidate) => candidate.key === key)
    const focused = slot === focusedSlot
    if (!tab)
      return (
        <div
          className={`pane-empty ${focused ? 'focused' : ''}`}
          onMouseDown={() => setFocusedSlot(slot)}
        >
          <Terminal size={22} />
          <p>空白分屏</p>
          <span>点击上方标签放入此处，或从左侧连接主机。</span>
        </div>
      )
    if (!tab.session) {
      if (tab.hibernated && tab.hibernatedInfo) {
        return (
          <div
            className={`pane-empty placeholder ${focused ? 'focused' : ''}`}
            onMouseDown={() => setFocusedSlot(slot)}
          >
            {isLocalHost(tab.host) ? <Terminal size={22} /> : <Server size={22} />}
            <p>{tab.host.name} · 正在恢复会话…</p>
            <span>正在从后台 VT 快照恢复终端画面。</span>
          </div>
        )
      }
      return (
        <div
          className={`pane-empty placeholder ${focused ? 'focused' : ''}`}
          onMouseDown={() => setFocusedSlot(slot)}
        >
          {isLocalHost(tab.host) ? <Terminal size={22} /> : <Server size={22} />}
          <p>{tab.host.name} · 未连接</p>
          <span>后台没有可恢复的会话，点击下方按钮新建连接。</span>
          <button
            className="button secondary small"
            onClick={() => void startDirectConnect(tab.host, { replaceKey: tab.key })}
          >
            <RotateCcw size={14} />
            重新连接
          </button>
        </div>
      )
    }
    const session = tab.session
    const localTab = isLocalHost(tab.host)
    return (
      <TerminalPane
        key={session.info.id}
        slot={slot}
        tabKey={tab.key}
        sessionID={session.info.id}
        controller={session.controller}
        title={tab.host.name}
        protocol={localTab ? 'LOCAL' : 'SSH'}
        production={!!tab.host.production}
        focused={focused && !(editor && editorLayout === 'full')}
        suspended={Boolean(editor && editorLayout === 'full')}
        canZoom={split !== 'single'}
        zoomed={zoomedSlot === slot}
        allowDrop={!localTab}
        onToggleZoom={handlePaneToggleZoom}
        searchRequest={focused ? searchRequest : 0}
        onFocus={handlePaneFocus}
        onDrop={handlePaneDrop}
        onInsertPath={handlePaneInsertPath}
        onReconnect={handlePaneReconnect}
      />
    )
  }

  const connectingJumpChain = useMemo(() => {
    if (!connecting?.host.jumpHostId) return []
    const chain: HostProfile[] = []
    const seen = new Set<string>([connecting.host.id])
    let currentID: string | undefined = connecting.host.jumpHostId
    while (currentID && !seen.has(currentID) && chain.length < 4) {
      seen.add(currentID)
      const hop = hostByID.get(currentID)
      if (!hop) break
      chain.unshift(hop)
      currentID = hop.jumpHostId
    }
    return chain
  }, [connecting, hostByID])

  const paletteShortcut = currentBindings['palette.open']
    ? describe(currentBindings['palette.open'])
    : ''
  const passthroughShortcut = currentBindings['input.passthrough']
    ? describe(currentBindings['input.passthrough'])
    : ''
  const activeSSH = !!(active && activeSession && !isLocalHost(active.host))
  const effectiveSidebarView: 'hosts' | 'files' =
    activeSSH && filesDock === 'left' ? sidebarView : 'hosts'
  const filesPanelActive =
    activeSSH && (filesDock === 'left' ? sidebar && sidebarView === 'files' : filesVisible)
  filesPanelActiveRef.current = filesPanelActive
  activeTerminalIDRef.current = activeSession?.info.id
  const splitEditor = Boolean(editor && editorLayout === 'split')
  const fullEditor = Boolean(editor && editorLayout === 'full')

  function toggleFilesPanel() {
    if (!activeSSH) return
    if (filesDock === 'left') {
      if (sidebar && sidebarView === 'files') {
        setSidebar(false)
      } else {
        setSidebar(true)
        chooseSidebarView('files')
      }
    } else {
      setFilesVisible((visible) => !visible)
    }
  }

  function scheduleAutoCd(session: Session, rawPath: string) {
    const cmd = shellCdCommand(rawPath)
    if (!cmd) return
    let done = false
    const fire = () => {
      if (done) return
      done = true
      unsubscribe()
      window.setTimeout(() => {
        if (!session.controller.ready()) return
        if (session.controller.terminal.buffer.active.type === 'alternate') {
          notice('检测到终端正在运行全屏程序，未自动执行 cd。')
          return
        }
        session.controller.sendText(cmd)
        session.controller.focus()
      }, 250)
    }
    const unsubscribe = session.controller.subscribe(() => {
      const state = session.controller.snapshot()
      if (state === 'connected') fire()
      else if (state === 'exited' || state === 'disconnected') {
        done = true
        unsubscribe()
      }
    })
    if (session.controller.snapshot() === 'connected') fire()
  }

  function openHostProject(host: HostProfile, path: string) {
    const existingTab = tabsRef.current.find((tab) => tab.host.id === host.id)
    const existingInfo = existingTab ? tabTerminalInfo(existingTab) : undefined
    if (existingTab && existingInfo) {
      if (!focusTab(existingTab.key)) return
      const targetSession = tabsRef.current.find((tab) => tab.key === existingTab.key)?.session
      if (targetSession) {
        const termID = existingInfo.id
        setDirectories((previous) => ({ ...previous, [termID]: path }))
        setFileReveal((prev) => ({ terminalID: termID, path, serial: (prev?.serial ?? 0) + 1 }))
        setProjects((previous) => recordProjectVisit(previous, host.id, path))
        if (filesDock === 'left') {
          setSidebar(true)
          chooseSidebarView('files')
        } else {
          setFilesVisible(true)
        }
        scheduleAutoCd(targetSession, path)
        return
      }
    }
    pendingProjectRef.current = { hostId: host.id, path }
    void startDirectConnect(host, { replaceKey: existingTab?.key })
  }

  function togglePinForHost(hostID: string, path: string) {
    if (hostID.startsWith('quick:')) {
      notice('临时快速连接主机暂不支持收藏项目，请先保存主机配置。')
      return
    }
    const result = toggleProjectPin(projects, hostID, path)
    if (result.limitReached) {
      notice('已达 200 个项目收藏上限，请先取消部分收藏后再试。')
      return
    }
    setProjects(result.projects)
    const ws = buildWorkspace(result.projects)
    latestWorkspaceRef.current = ws
    persistWorkspace(ws, true)
    notice(result.pinned ? `已收藏项目：${projectDisplayName({ path })}` : '已取消收藏项目')
  }

  function removeProjectForHost(hostID: string, path: string) {
    const next = removeProject(projects, hostID, path)
    setProjects(next)
    const ws = buildWorkspace(next)
    latestWorkspaceRef.current = ws
    persistWorkspace(ws, true)
  }

  function cdTerminalToPath(terminalID: string, rawPath: string) {
    const cmd = shellCdCommand(rawPath)
    if (!cmd) return
    const targetTab = tabsRef.current.find((item) => item.session?.info.id === terminalID)
    if (!targetTab?.session?.controller.sendText(cmd)) {
      notice('终端连接尚未就绪，未执行 cd。')
      return
    }
    focusTab(targetTab.key)
    targetTab.session.controller.focus()
  }

  const paletteItems: PaletteItem[] = paletteOpen
    ? [
    ...tabs.map((tab) => ({
      id: `session:${tab.key}`,
      group: '会话' as const,
      title: tab.host.name,
      subtitle: isLocalHost(tab.host)
        ? '本地终端 (Shell)'
        : `${tab.host.username}@${tab.host.hostname}:${tab.host.port}`,
      badge: tab.session
        ? tab.key === focusedKey
          ? '当前'
          : '活跃'
        : tab.hibernatedInfo
          ? '休眠'
          : '未连接',
      run: () => {
        if (focusTab(tab.key)) scheduleTerminalFocus()
      },
    })),
    ...projects
      .filter((project) => hostByID.has(project.hostId))
      .map((project) => {
        const host = hostByID.get(project.hostId)!
        return {
          id: `project:${project.hostId}:${project.path}`,
          group: '项目' as const,
          title: projectDisplayName(project),
          subtitle: `${host.name} · ${project.path}`,
          keywords: `${host.name} ${project.path} project 目录 项目`,
          badge: project.pinned ? '收藏' : '最近',
          run: () => openHostProject(host, project.path),
        }
      }),
    ...(localTerminalEnabled
      ? [
          {
            id: 'host:local',
            group: '主机' as const,
            title: '本地终端',
            subtitle: '打开本机默认 Shell (PTY)',
            keywords: 'local shell terminal pty',
            badge: 'LOCAL',
            run: openLocalTerminal,
          },
        ]
      : []),
    ...allKnownHosts.map((host) => ({
      id: `host:${host.id}`,
      group: '主机' as const,
      title: host.name,
      subtitle: `${host.username ? `${host.username}@` : ''}${host.hostname}:${host.port}`,
      keywords: `${host.group} ${host.proxyCommand ?? ''}`,
      badge: host.id.startsWith('sshcfg:') ? 'CONFIG' : host.production ? '生产' : undefined,
      run: () => void startDirectConnect(host),
    })),
    ...(snippetsQuery.data ?? []).map((snippet) => ({
      id: `snippet:${snippet.id}`,
      group: '片段' as const,
      title: snippet.name,
      subtitle: snippet.command,
      keywords: snippet.description,
      badge: activeSession?.controller.ready() ? '插入' : '打开面板',
      run: () => {
        if (active && activeSession?.controller.ready()) {
          const lines = commandLines(snippet.command).length
          const targetAddress = isLocalHost(active.host)
            ? 'localhost (本机)'
            : `${active.host.username}@${active.host.hostname}:${active.host.port}`
          if (
            lines > 1 &&
            !window.confirm(
              [
                `「${snippet.name}」共 ${lines} 行。插入时每个换行都等于按下回车：`,
                `前 ${lines - 1} 行会立即在 ${active.host.name} (${targetAddress}) 上执行，只有最后一行留在提示符等你检查。`,
                ...(active.host.production ? ['注意：这是生产主机。'] : []),
                '',
                '继续插入？',
              ].join('\n'),
            )
          ) {
            return
          }
          if (activeSession.controller.sendText(terminalInput(snippet.command, false))) {
            notice(`已插入片段「${snippet.name}」（未自动回车）。`)
            scheduleTerminalFocus()
            return
          }
        }
        setCommands('snippets')
      },
    })),
    {
      id: 'act:passthrough',
      group: '操作',
      title: passthrough ? '退出按键直通模式' : '开启按键直通模式',
      subtitle: '屏蔽其余工作台快捷键，直接交给终端内程序（agy / Zellij / Neovim）',
      keywords: 'lock unlock passthrough agy zellij vim 透传 直通',
      shortcut: passthroughShortcut,
      run: () => {
        runAction('input.passthrough')
        scheduleTerminalFocus()
      },
    },
    ...(split !== 'single'
      ? [
          {
            id: 'act:zoom',
            group: '操作' as const,
            title: zoomedSlot !== null ? '还原分屏布局' : '放大当前分屏 (Zoom)',
            keywords: 'zoom maximize split 放大 还原',
            shortcut: currentBindings['pane.zoom'] ? describe(currentBindings['pane.zoom']) : '',
            run: () => {
              toggleZoom(focusedSlot)
              scheduleTerminalFocus()
            },
          },
        ]
      : []),
    ...(['single', 'columns', 'rows', 'grid'] as Split[]).map((mode) => ({
      id: `act:layout:${mode}`,
      group: '操作' as const,
      title:
        mode === 'single'
          ? '切换单屏'
          : mode === 'columns'
            ? '切换左右分屏'
            : mode === 'rows'
              ? '切换上下分屏'
              : '切换四宫格',
      keywords: `layout split ${mode}`,
      shortcut: currentBindings[`layout.${mode}`]
        ? describe(currentBindings[`layout.${mode}`])
        : '',
      run: () => {
        changeSplit(mode)
        scheduleTerminalFocus()
      },
    })),
    {
      id: 'act:files',
      group: '操作',
      title: filesPanelActive ? '收起远端文件树' : '展开远端文件树',
      keywords: 'sftp files tree drawer 文件 目录树',
      shortcut: currentBindings['files.toggle'] ? describe(currentBindings['files.toggle']) : '',
      run: () => {
        toggleFilesPanel()
        scheduleTerminalFocus()
      },
    },
    ...(active && activeSession && !isLocalHost(active.host)
      ? [
          {
            id: 'act:vscode',
            group: '操作' as const,
            title: '在 VS Code 中打开当前远端目录',
            keywords: 'vscode remote ssh 打开 编辑器',
            run: () => {
              openInVSCode(
                active.host,
                directories[activeSession.info.id] ??
                  latestProjectPath(projects, active.host.id) ??
                  cwd[activeSession.info.id]?.path ??
                  '/',
                notice,
              )
              scheduleTerminalFocus()
            },
          },
        ]
      : []),
    {
      id: 'act:tunnels',
      group: '操作',
      title: '打开端口转发隧道 / 发现远端端口',
      keywords: 'tunnel port forward -L 端口 转发',
      shortcut: currentBindings['tunnels.toggle']
        ? describe(currentBindings['tunnels.toggle'])
        : '',
      run: () => setDrawer('tunnels'),
    },
    {
      id: 'act:transfers',
      group: '操作',
      title: '打开传输任务',
      keywords: 'upload download transfer 上传 下载',
      shortcut: currentBindings['transfers.toggle']
        ? describe(currentBindings['transfers.toggle'])
        : '',
      run: () => setDrawer('transfers'),
    },
    {
      id: 'act:snippets',
      group: '操作',
      title: '打开命令片段与广播',
      keywords: 'snippets broadcast 命令 广播',
      shortcut: currentBindings['snippets.open'] ? describe(currentBindings['snippets.open']) : '',
      run: () => setCommands('snippets'),
    },
    ...(keyboardLockSupported
      ? [
          {
            id: 'act:keyboard-lock',
            group: '操作' as const,
            title: keyboardLocked ? '退出全屏键盘锁' : '进入全屏键盘锁',
            subtitle: '在全屏下尽量接管系统与浏览器快捷键',
            keywords: 'fullscreen keyboard lock 全屏 锁键',
            run: () => {
              void toggleKeyboardLock()
              scheduleTerminalFocus()
            },
          },
        ]
      : []),
    {
      id: 'act:new-host',
      group: '操作',
      title: '新建 SSH 主机配置',
      keywords: 'new host add 新建',
      shortcut: currentBindings['connect.quick'] ? describe(currentBindings['connect.quick']) : '',
      run: () => setHostDialog('new'),
    },
    {
      id: 'act:import',
      group: '操作',
      title: '导入 OpenSSH 配置',
      keywords: 'import ssh config 导入',
      run: () => setImporting(true),
    },
    {
      id: 'act:theme',
      group: '操作',
      title: theme === 'dark' ? '切换浅色主题' : '切换深色主题',
      keywords: 'theme dark light 主题',
      run: () => {
        toggleTheme()
        scheduleTerminalFocus()
      },
    },
    {
      id: 'act:settings',
      group: '操作',
      title: '打开工作区设置',
      keywords: 'settings preferences keybindings 设置 快捷键',
      run: () => setSettings('appearance'),
    },
  ]
    : []

  function insertPathIntoTerminal(terminalID: string, rawPath: string, showToast = false) {
    const formatted = formatInsertedPath(rawPath)
    if (!formatted) return
    const targetTab = tabsRef.current.find((item) => item.session?.info.id === terminalID)
    if (!targetTab?.session) {
      notice('目标终端已关闭，无法写入路径。')
      return
    }
    if (!targetTab.session.controller.sendText(formatted)) {
      notice('终端连接尚未就绪，未写入路径。')
      return
    }
    if (showToast) notice(`已写入路径：${rawPath}`)
    else {
      focusTab(targetTab.key)
      targetTab.session.controller.focus()
    }
  }

  const sidebarModeTabs =
    activeSSH && filesDock === 'left' ? (
      <div className="sidebar-mode-tabs" role="tablist" aria-label="侧边栏视图">
        <button
          type="button"
          role="tab"
          aria-selected={effectiveSidebarView === 'hosts'}
          className={effectiveSidebarView === 'hosts' ? 'selected' : ''}
          onClick={() => chooseSidebarView('hosts')}
        >
          主机
        </button>
        <button
          type="button"
          role="tab"
          aria-selected={effectiveSidebarView === 'files'}
          className={effectiveSidebarView === 'files' ? 'selected' : ''}
          onClick={() => chooseSidebarView('files')}
        >
          文件
        </button>
      </div>
    ) : undefined

  const renderFilePanel = (dock: 'left' | 'right', headerTabs?: React.ReactNode) => {
    if (!active || !activeSession || isLocalHost(active.host)) return null
    const hostProjects = projectsForHost(projects, active.host.id)
    const activeDir =
      directories[activeSession.info.id] ?? latestProjectPath(projects, active.host.id) ?? '.'
    return (
      <FilePanel
        key={activeSession.info.id}
        terminalID={activeSession.info.id}
        hostLabel={`${active.host.username}@${active.host.hostname}:${active.host.port}`}
        initialPath={activeDir}
        cwd={cwd[activeSession.info.id]?.path}
        terminalActivity={terminalActivity}
        revealRequest={fileReveal?.terminalID === activeSession.info.id ? fileReveal : undefined}
        headerTabs={headerTabs}
        dock={dock}
        pinnedProjects={hostProjects.pinned}
        recentProjects={hostProjects.recent}
        isPathPinned={(path) => isProjectPinned(projects, active.host.id, path)}
        onTogglePinProject={
          active.host.id.startsWith('quick:')
            ? undefined
            : (path) => togglePinForHost(active.host.id, path)
        }
        onRemoveProject={(path) => removeProjectForHost(active.host.id, path)}
        onCdTerminal={(path) => cdTerminalToPath(activeSession.info.id, path)}
        onRevealHandled={(serial) =>
          setFileReveal((prev) => (prev && prev.serial === serial ? null : prev))
        }
        onToggleDock={toggleFilesDock}
        onInsertPath={(path) => insertPathIntoTerminal(activeSession.info.id, path)}
        onOpenInVSCode={(dir) => openInVSCode(active.host, dir, notice)}
        onDirectory={(path) => {
          setDirectories((previous) =>
            previous[activeSession.info.id] === path
              ? previous
              : { ...previous, [activeSession.info.id]: path },
          )
          if (path.startsWith('/')) {
            setProjects((previous) => {
              const latest = latestProjectPath(previous, active.host.id)
              if (latest === path) return previous
              return recordProjectVisit(previous, active.host.id, path)
            })
          }
        }}
        onUpload={(items, directory) => prepareUpload(active, items, directory)}
        onDownload={(entry) => {
          downloads.start({
            terminalID: activeSession.info.id,
            host: active.host.name,
            path: entry.path,
            kind: entry.directory ? 'archive' : 'file',
            name: entry.name,
            size: entry.directory ? undefined : entry.size,
          })
          setDrawer('transfers')
        }}
        onEdit={(path) => {
          if (editor && !canCloseEditor()) return
          editorDirty.current = false
          setEditor({ terminalID: activeSession.info.id, path })
        }}
        onPreview={(path) =>
          setPeekTarget({
            terminalID: activeSession.info.id,
            hostName: active.host.name,
            isLocal: isLocalHost(active.host),
            path,
          })
        }
        onHide={() => (dock === 'left' ? setSidebar(false) : setFilesVisible(false))}
      />
    )
  }

  return (
    <div className={`workbench ${resizingSidebar ? 'resizing-sidebar' : ''}`}>
      <div className="workbench-body">
        {sidebar && (
          <div className="sidebar-shell" style={{ width: `${sidebarWidth}px` }}>
            {effectiveSidebarView === 'files' ? (
              renderFilePanel('left', sidebarModeTabs)
            ) : (
              <HostSidebar
                hosts={hosts}
                sshConfigHosts={sshConfigHosts}
                sshConfigLoading={sshConfigQuery.isFetching}
                query={query}
                onQuery={setQuery}
                activeHost={active?.host.id}
                connectedHosts={connectedHosts}
                onConnect={(host) => void startDirectConnect(host)}
                onEdit={setHostDialog}
                onCreate={() => setHostDialog('new')}
                onImport={() => setImporting(true)}
                onRefreshSSHConfig={() => void sshConfigQuery.refetch()}
                localTerminal={localTerminalEnabled}
                onLocalTerminal={openLocalTerminal}
                searchShortcut={
                  currentBindings['hosts.search'] ? describe(currentBindings['hosts.search']) : ''
                }
                headerTabs={sidebarModeTabs}
                onHide={() => setSidebar(false)}
                projects={projects}
                onOpenProject={openHostProject}
                onOpenProjectVSCode={(host, path) => openInVSCode(host, path, notice)}
              />
            )}
            <div
              className={`sidebar-resizer ${resizingSidebar ? 'resizing' : ''}`}
              role="separator"
              aria-orientation="vertical"
              aria-label="调整侧边栏宽度"
              aria-valuenow={Math.round(sidebarWidth)}
              aria-valuemin={SIDEBAR_MIN_WIDTH}
              aria-valuemax={SIDEBAR_MAX_WIDTH}
              aria-valuetext={`${Math.round(sidebarWidth)} 像素`}
              tabIndex={0}
              title="拖动调整侧边栏宽度（双击恢复默认，方向键微调）"
              onPointerDown={startSidebarResize}
              onPointerMove={moveSidebarResize}
              onPointerUp={endSidebarResize}
              onPointerCancel={endSidebarResize}
              onKeyDown={handleSidebarResizerKeyDown}
              onDoubleClick={resetSidebarWidth}
            />
          </div>
        )}
        <main className="main-workspace">
          <div className="tab-bar">
            <button
              className="icon-button sidebar-toggle"
              aria-label={
                sidebar
                  ? effectiveSidebarView === 'files'
                    ? '收起文件树'
                    : '收起主机列表'
                  : effectiveSidebarView === 'files'
                    ? '展开文件树'
                    : '展开主机列表'
              }
              title={
                sidebar
                  ? effectiveSidebarView === 'files'
                    ? '收起文件树'
                    : '收起主机列表'
                  : effectiveSidebarView === 'files'
                    ? '展开文件树'
                    : '展开主机列表'
              }
              onClick={() => setSidebar(!sidebar)}
            >
              {sidebar ? <PanelLeftClose size={16} /> : <PanelLeftOpen size={16} />}
            </button>
            {tabs.length === 0 ? (
              <div className="overview-tab">
                <Terminal size={14} />
                <span>快速启动</span>
              </div>
            ) : (
              <TabStrip
                tabs={tabs.map((tab) => ({
                  key: tab.key,
                  title: tab.host.name,
                  color: tab.host.color,
                  production: !!tab.host.production,
                  connected: Boolean(tabTerminalInfo(tab)),
                  visible: slots.includes(tab.key),
                  focused: tab.key === focusedKey,
                }))}
                onSelect={focusTab}
                onClose={(key) => void closeTab(key)}
                onReorder={reorder}
              />
            )}
            <button
              className="icon-button new-session"
              title="新建主机配置"
              aria-label="新建连接配置"
              onClick={() => setHostDialog('new')}
            >
              <Plus size={15} />
            </button>
            {localTerminalEnabled && (
              <button
                className="icon-button new-session"
                title="打开本地终端"
                aria-label="打开本地终端"
                onClick={openLocalTerminal}
              >
                <Terminal size={15} />
              </button>
            )}
            <div className="tab-spacer" />
            {quickConnecting && (
              <div className="connecting-pill" role="status">
                <LoaderCircle size={13} className="spin" />
                <span>正在连接 {quickConnecting}…</span>
                <button
                  type="button"
                  aria-label="取消连接"
                  onClick={() => {
                    directConnectSeqRef.current++
                    directAttempt.cancel()
                    pendingProjectRef.current = null
                    setQuickConnecting(null)
                  }}
                >
                  <X size={12} />
                </button>
              </div>
            )}
            <div className="topbar-tools">
              {passthrough && (
                <button
                  type="button"
                  className="passthrough-chip"
                  title="点击退出直通模式，恢复工作台快捷键"
                  onClick={() => runAction('input.passthrough')}
                >
                  <Lock size={12} />
                  <span>
                    直通中{passthroughShortcut ? ` · ${passthroughShortcut} 退出` : ''}
                  </span>
                </button>
              )}
              <button
                className="icon-button"
                title={`命令面板${paletteShortcut ? ` (${paletteShortcut})` : ''}`}
                aria-label="打开命令面板"
                onClick={() => setPaletteOpen(true)}
              >
                <Search size={15} />
              </button>
              {tabs.length > 0 && !passthrough && (
                <button
                  className="icon-button"
                  title={`开启按键直通模式${passthroughShortcut ? ` (${passthroughShortcut})` : ''}`}
                  aria-label="开启按键直通模式"
                  onClick={() => runAction('input.passthrough')}
                >
                  <Unlock size={14} />
                </button>
              )}
              {keyboardLockSupported && (
                <button
                  className={`icon-button ${keyboardLocked ? 'active' : ''}`}
                  title={keyboardLocked ? '退出全屏键盘锁' : '进入全屏键盘锁'}
                  aria-label={keyboardLocked ? '退出全屏键盘锁' : '进入全屏键盘锁'}
                  aria-pressed={keyboardLocked}
                  onClick={() => void toggleKeyboardLock()}
                >
                  <Keyboard size={15} />
                </button>
              )}
              {tabs.length > 0 && (
                <div className="split-switcher" role="group" aria-label="分屏布局">
                  {splitIcons.map(([value, label, Icon]) => (
                    <button
                      key={value}
                      className={`icon-button ${split === value ? 'selected' : ''}`}
                      aria-label={label}
                      aria-pressed={split === value}
                      title={label}
                      onClick={() => changeSplit(value)}
                    >
                      <Icon size={14} />
                    </button>
                  ))}
                  <button
                    className="icon-button"
                    aria-label="多主机广播"
                    title="多主机广播"
                    disabled={commandTargets.length === 0}
                    onClick={() => setCommands('broadcast')}
                  >
                    <Megaphone size={14} />
                  </button>
                </div>
              )}
              {activeSSH && (
                <button
                  className={`topbar-chip ${filesPanelActive ? 'active' : ''}`}
                  aria-label="切换文件面板"
                  aria-pressed={filesPanelActive}
                  title="远端文件树（SFTP）"
                  onClick={toggleFilesPanel}
                >
                  <Files size={14} />
                  <span>文件</span>
                </button>
              )}
              <button
                className={`icon-button tool-badge-btn ${drawer === 'transfers' ? 'active' : ''}`}
                title="传输任务"
                aria-label="显示传输任务"
                onClick={() => setDrawer(drawer === 'transfers' ? null : 'transfers')}
              >
                <ArrowDownToLine size={15} />
                {pendingCount > 0 && <i>{pendingCount}</i>}
              </button>
              <TunnelBadgeButton
                active={drawer === 'tunnels'}
                onClick={() => setDrawer(drawer === 'tunnels' ? null : 'tunnels')}
              />
              <button
                className={`icon-button ${commands ? 'active' : ''}`}
                title="命令片段"
                aria-label="命令片段与广播"
                onClick={() => setCommands('snippets')}
              >
                <Command size={15} />
              </button>
              <button
                className="icon-button"
                title={theme === 'dark' ? '切换浅色主题' : '切换深色主题'}
                aria-label={theme === 'dark' ? '切换浅色主题' : '切换深色主题'}
                onClick={toggleTheme}
              >
                {theme === 'dark' ? <Sun size={15} /> : <Moon size={15} />}
              </button>
              <button
                className="icon-button"
                title="工作区设置"
                aria-label="工作区设置"
                onClick={() => setSettings('appearance')}
              >
                <Settings2 size={15} />
              </button>
            </div>
          </div>
          {hostsQuery.isError && (
            <div className="workspace-warning">
              {messageOf(hostsQuery.error)}
              <button onClick={() => void hostsQuery.refetch()}>重试</button>
            </div>
          )}
          {oldSessions.length > 0 && (
            <div className="workspace-warning">
              后台有 {oldSessions.length} 个运行中会话（默认不会自动关闭）。
              <button onClick={resumeOldSessions}>全部打开</button>
              <button onClick={() => void closeRetained()}>全部关闭</button>
            </div>
          )}
          {tabs.length === 0 ? (
            <WelcomePage
              hosts={hosts}
              sshConfigHosts={sshConfigHosts}
              version={auth.version}
              localTerminal={localTerminalEnabled}
              onLocalTerminal={openLocalTerminal}
              onCreate={() => setHostDialog('new')}
              onImport={() => setImporting(true)}
              onTunnels={() => setDrawer('tunnels')}
              onConnect={(host) => void startDirectConnect(host)}
              onQuickConnect={handleQuickConnect}
            />
          ) : (
            <div
              ref={sessionWorkspaceRef}
              className={`session-workspace${splitEditor ? ' editor-split' : ''}${fullEditor ? ' editor-full' : ''}${resizingEditor ? ' resizing-editor' : ''}`}
              style={
                splitEditor
                  ? ({
                      '--terminal-split-grow': editorSplitRatio,
                      '--editor-split-grow': 100 - editorSplitRatio,
                    } as CSSProperties)
                  : undefined
              }
            >
              <div className="terminal-stage" style={{ display: fullEditor ? 'none' : undefined }}>
                <PaneGrid
                  split={split}
                  sizes={sizes}
                  zoomedSlot={zoomedSlot}
                  onSizes={setSizes}
                  render={renderSlot}
                />
              </div>
              {splitEditor && (
                <div
                  className={`editor-resizer ${resizingEditor ? 'resizing' : ''}`}
                  role="separator"
                  aria-orientation="vertical"
                  aria-label="调整终端与编辑器分栏宽度"
                  aria-valuenow={Math.round(editorSplitRatio)}
                  aria-valuemin={EDITOR_SPLIT_MIN}
                  aria-valuemax={EDITOR_SPLIT_MAX}
                  aria-valuetext={`终端 ${Math.round(editorSplitRatio)}% / 编辑器 ${Math.round(100 - editorSplitRatio)}%`}
                  tabIndex={0}
                  title="拖动调整终端与编辑器分栏比例（双击恢复均分，方向键微调）"
                  onPointerDown={(event) => {
                    const container = sessionWorkspaceRef.current
                    if (!container) return
                    const terminalEl = container.querySelector('.terminal-stage')
                    const editorEl = container.querySelector('.editor-panel')
                    const totalWidth =
                      (terminalEl?.getBoundingClientRect().width ?? 0) +
                      (editorEl?.getBoundingClientRect().width ?? 0)
                    if (totalWidth <= 0) return
                    event.preventDefault()
                    event.currentTarget.setPointerCapture(event.pointerId)
                    editorSplitRef.current = {
                      startX: event.clientX,
                      startRatio: editorSplitRatio,
                      width: totalWidth,
                    }
                    setResizingEditor(true)
                  }}
                  onPointerMove={(event) => {
                    const drag = editorSplitRef.current
                    if (!drag) return
                    const deltaPct = ((event.clientX - drag.startX) / drag.width) * 100
                    pendingEditorSplitRatioRef.current = clampEditorSplitRatio(
                      drag.startRatio + deltaPct,
                    )
                    if (editorResizeFrameRef.current !== null) return
                    editorResizeFrameRef.current = requestAnimationFrame(() => {
                      editorResizeFrameRef.current = null
                      if (pendingEditorSplitRatioRef.current !== null) {
                        setEditorSplitRatio(pendingEditorSplitRatioRef.current)
                      }
                    })
                  }}
                  onPointerUp={endEditorResize}
                  onPointerCancel={endEditorResize}
                  onLostPointerCapture={endEditorResize}
                  onKeyDown={handleEditorResizerKeyDown}
                  onDoubleClick={() => applyEditorSplitRatio(EDITOR_SPLIT_DEFAULT)}
                />
              )}
              {editor && (
                <Suspense fallback={null}>
                  <EditorPanel
                    key={`${editor.terminalID}:${editor.path}`}
                    source={{ kind: 'remote', ...editor }}
                    theme={theme}
                    layoutMode={editorLayout}
                    onToggleLayout={() =>
                      setEditorLayout((current) => (current === 'split' ? 'full' : 'split'))
                    }
                    onClose={clearEditor}
                    onDirtyChange={setDirty}
                    onSaved={() =>
                      invalidateDirectoryPaths(queries, editor.terminalID, [
                        parentPath(editor.path),
                      ])
                    }
                  />
                </Suspense>
              )}
              {filesDock === 'right' && filesVisible && renderFilePanel('right')}
            </div>
          )}
          <Suspense fallback={null}>
            {drawer === 'transfers' && (
              <TransferDrawer
                transfers={transfers.transfers}
                downloads={downloads.downloads}
                onCancel={transfers.cancel}
                onCancelDownload={downloads.cancel}
                onRetry={transfers.retry}
                onClear={transfers.clearFinished}
                onClearDownloads={downloads.clearFinished}
                onClose={() => setDrawer(null)}
              />
            )}
            {drawer === 'tunnels' && (
              <TunnelDrawer
                key={
                  active && activeSession && !isLocalHost(active.host)
                    ? activeSession.info.id
                    : 'none'
                }
                auth={auth}
                hosts={allKnownHosts}
                activeTerminalID={
                  active && activeSession && !isLocalHost(active.host)
                    ? activeSession.info.id
                    : undefined
                }
                activeHostName={active?.host.name}
                toggleKeys={currentBindings['tunnels.toggle']}
                onForwardStarted={rememberForward}
                onForwardStopped={forgetForward}
                onClose={() => {
                  setDrawer(null)
                  activeSession?.controller.focus()
                }}
              />
            )}
          </Suspense>
        </main>
      </div>
      <Suspense fallback={null}>
        {hostDialog && (
        <HostDialog
          auth={auth}
          hosts={hosts}
          host={hostDialog === 'new' ? undefined : hostDialog}
          onClose={() => setHostDialog(null)}
        />
      )}
      {connecting && (
        <ConnectionDialog
          key={
            connecting.initialAttempt?.id ??
            `${connecting.host.id}:${connecting.replaceKey ?? ''}`
          }
          auth={auth}
          host={connecting.host}
          jumpChain={connectingJumpChain}
          quickConnect={connecting.quickConnect}
          initialAttempt={connecting.initialAttempt}
          initialError={connecting.initialError}
          initialErrorDetail={connecting.initialErrorDetail}
          promptMode={connecting.promptMode}
          purpose={{ kind: 'terminal', rows: 28, cols: 100 }}
          onClose={() => {
            pendingProjectRef.current = null
            setConnecting(null)
          }}
          onConnected={connected}
        />
      )}
      {upload && upload.tab.session && (
        <UploadDialog
          host={`${upload.tab.host.username}@${upload.tab.host.hostname}:${upload.tab.host.port}`}
          items={upload.items}
          suggestedDirectory={upload.directory}
          fromShell={upload.fromShell}
          onClose={() => setUpload(null)}
          onConfirm={(directory) => {
            try {
              transfers.enqueue(
                upload.tab.session!.info.id,
                upload.tab.host.name,
                directory,
                upload.items,
              )
              setDrawer('transfers')
              setUpload(null)
            } catch (problem) {
              notice(messageOf(problem))
            }
          }}
        />
      )}
      {commands && (
        <SnippetPanel
          mode={commands}
          active={activeTarget}
          targets={commandTargets}
          onModeChange={setCommands}
          onBroadcastTargetsChange={handleBroadcastTargetsChange}
          onClose={() => {
            broadcastTargetsRef.current = new Set()
            setCommands(null)
            scheduleTerminalFocus()
          }}
        />
      )}
      {importing && (
        <ImportDialog
          auth={auth}
          onClose={() => setImporting(false)}
          onImported={() => void queries.invalidateQueries({ queryKey: ['hosts'] })}
        />
      )}
      {peekTarget && (
        <QuickPeekModal
          target={peekTarget}
          onNavigate={setPeekTarget}
          onOpenInFiles={(directory) => {
            const targetTab = tabsRef.current.find(
              (item) => tabTerminalInfo(item)?.id === peekTarget.terminalID,
            )
            if (targetTab && !focusTab(targetTab.key)) return
            setDirectories((previous) => ({ ...previous, [peekTarget.terminalID]: directory }))
            setFileReveal((prev) => ({
              terminalID: peekTarget.terminalID,
              path: directory,
              serial: (prev?.serial ?? 0) + 1,
            }))
            if (filesDock === 'left') {
              setSidebar(true)
              chooseSidebarView('files')
            } else {
              setFilesVisible(true)
            }
          }}
          onInsertPath={(path) => insertPathIntoTerminal(peekTarget.terminalID, path, true)}
          onOpenInVSCode={(directory) => {
            const targetTab = tabsRef.current.find(
              (item) => tabTerminalInfo(item)?.id === peekTarget.terminalID,
            )
            if (targetTab) openInVSCode(targetTab.host, directory, notice)
          }}
          onDownload={(path, name, size) => {
            downloads.start({
              terminalID: peekTarget.terminalID,
              host: peekTarget.hostName,
              path,
              kind: 'file',
              name,
              size,
            })
            setDrawer('transfers')
          }}
          isPathPinned={(path) => {
            const targetTab = tabsRef.current.find(
              (item) => tabTerminalInfo(item)?.id === peekTarget.terminalID,
            )
            return targetTab ? isProjectPinned(projects, targetTab.host.id, path) : false
          }}
          onTogglePinProject={(path) => {
            const targetTab = tabsRef.current.find(
              (item) => tabTerminalInfo(item)?.id === peekTarget.terminalID,
            )
            if (!targetTab) return
            togglePinForHost(targetTab.host.id, path)
          }}
          onOpenInEditor={(path) => {
            if (editor && !canCloseEditor()) return
            editorDirty.current = false
            setEditor({ terminalID: peekTarget.terminalID, path })
          }}
          onClose={() => {
            setPeekTarget(null)
            scheduleTerminalFocus()
          }}
        />
      )}
      {paletteOpen && (
        <CommandPalette
          items={paletteItems}
          onClose={(reason = 'dismiss') => {
            setPaletteOpen(false)
            if (reason === 'dismiss') scheduleTerminalFocus()
          }}
        />
      )}
      {settings && (
        <SettingsDialog
          auth={auth}
          theme={theme}
          toggleTheme={toggleTheme}
          preferences={preferences}
          onPreferences={updatePreferences}
          initialSection={settings}
          canCloseEditor={canCloseEditor}
          onLogout={onLogout}
          onClose={() => setSettings(null)}
        />
      )}
      </Suspense>
    </div>
  )
}
