import { createContext, useCallback, useContext, useEffect, useLayoutEffect, useMemo, useRef, type ReactNode } from 'react'
import { useLocation, useNavigate, useNavigationType } from 'react-router-dom'

export interface ViewPosition {
  scrollY: number
  wallCount: number
  focusID: string
}

export interface ViewHistory {
  target: ViewPosition | null
  backFromItem: (fallback: string) => void
  backTo: (fallback: string) => void
}

interface Props {
  children: ReactNode
  wallCount?: () => number
}

interface RouteSnapshot {
  key: string
  path: string
}

const ViewHistoryContext = createContext<ViewHistory | null>(null)

function requestFrame(callback: FrameRequestCallback): number {
  if (typeof window.requestAnimationFrame === 'function') return window.requestAnimationFrame(callback)
  return window.setTimeout(() => callback(Date.now()), 0)
}

function cancelFrame(frame: number) {
  if (typeof window.cancelAnimationFrame === 'function') window.cancelAnimationFrame(frame)
  else window.clearTimeout(frame)
}

function historyEntryKey(state: { key?: unknown } | null): string {
  return typeof state?.key === 'string' ? state.key : 'default'
}

function isCurrentHistoryEntry(routeKey: string): boolean {
  return historyEntryKey(window.history.state) === routeKey
}

export function readViewPosition(value: unknown): ViewPosition | null {
  if (typeof value !== 'object' || value === null) return null
  const position = value as Partial<ViewPosition>
  return typeof position.scrollY === 'number' && Number.isFinite(position.scrollY) && position.scrollY >= 0
    && typeof position.wallCount === 'number' && Number.isSafeInteger(position.wallCount) && position.wallCount >= 0
    && typeof position.focusID === 'string' ? position as ViewPosition : null
}

export function saveViewPosition(position: ViewPosition) {
  window.history.replaceState({ ...window.history.state, __embyView: position }, '')
}

export function restoreViewPosition(position: ViewPosition) {
  window.scrollTo(0, position.scrollY)
  if (!position.focusID) return
  const card = Array.from(document.querySelectorAll<HTMLElement>('.wall-card, .r18-card, .react-r18-card'))
    .find(element => element.dataset.play === position.focusID || element.dataset.r18Id === position.focusID)
  if (!card) return
  if (!card.hasAttribute('tabindex')) card.tabIndex = -1
  card.focus({ preventScroll: true })
}

export function ViewHistoryProvider({ children, wallCount = () => 0 }: Props) {
  const location = useLocation()
  const navigationType = useNavigationType()
  const navigate = useNavigate()
  const popTarget = useRef<{ key: string; position: ViewPosition | null } | null>(null)
  const target = useMemo(() => {
    if (navigationType !== 'POP' || !isCurrentHistoryEntry(location.key)) return null
    const popped = popTarget.current
    return popped?.key === location.key ? popped.position : readViewPosition(window.history.state?.__embyView)
  }, [location.key, location.pathname, location.search, navigationType])
  const currentPosition = useRef(0)
  const positionByKey = useRef(new Map<string, number>())
  const pathByPosition = useRef(new Map<number, string>())
  const visited = useRef(new Set<number>())
  const initialized = useRef(false)
  const route = useRef<RouteSnapshot>({ key: location.key, path: `${location.pathname}${location.search}` })
  const wallCountRef = useRef(wallCount)
  wallCountRef.current = wallCount
  route.current = { key: location.key, path: `${location.pathname}${location.search}` }

  useLayoutEffect(() => {
    if (!initialized.current) {
      initialized.current = true
      currentPosition.current = 0
      positionByKey.current.set(location.key, 0)
    } else if (navigationType === 'PUSH') {
      currentPosition.current += 1
      const nextPos = currentPosition.current
      // 回退后再次发生 PUSH 时，清理已废弃的未来分支索引，避免旧分支路径干扰 backTo 判断。
      for (const pos of Array.from(visited.current)) {
        if (pos >= nextPos) {
          visited.current.delete(pos)
          pathByPosition.current.delete(pos)
        }
      }
      for (const [key, pos] of Array.from(positionByKey.current.entries())) {
        if (pos >= nextPos && key !== location.key) positionByKey.current.delete(key)
      }
      positionByKey.current.set(location.key, nextPos)
    } else if (navigationType === 'REPLACE') {
      positionByKey.current.set(location.key, currentPosition.current)
    } else {
      const previousPosition = positionByKey.current.get(location.key)
      if (previousPosition !== undefined) currentPosition.current = previousPosition
    }

    const position = currentPosition.current
    pathByPosition.current.set(position, `${location.pathname}${location.search}`)
    visited.current.add(position)
    popTarget.current = null
  }, [location.key, location.pathname, location.search, navigationType])

  const saveCurrent = useCallback(() => {
    if (!isCurrentHistoryEntry(route.current.key)) return
    const activeCard = document.activeElement?.closest<HTMLElement>('.wall-card, .r18-card, .react-r18-card')
    const focusID = activeCard?.dataset.play ?? activeCard?.dataset.r18Id ?? ''
    saveViewPosition({
      scrollY: Math.max(0, window.scrollY),
      wallCount: route.current.path.split('?')[0] === '/items' ? wallCountRef.current() : 0,
      focusID,
    })
  }, [])

  useEffect(() => {
    let scrollTimer = 0
    let focusFrame = 0
    const scrollRestoration = window.history.scrollRestoration
    if (scrollRestoration) window.history.scrollRestoration = 'manual'
    const clearPending = () => {
      if (scrollTimer) {
        window.clearTimeout(scrollTimer)
        scrollTimer = 0
      }
      if (focusFrame) {
        cancelFrame(focusFrame)
        focusFrame = 0
      }
    }
    // 滚动期间采用 160ms 防抖合并写盘，避免每帧调用 history.replaceState 触发 Safari/WebKit 频率限制（100 次 / 30s）。
    const scheduleScrollSave = () => {
      const routeKey = route.current.key
      if (scrollTimer) window.clearTimeout(scrollTimer)
      scrollTimer = window.setTimeout(() => {
        scrollTimer = 0
        if (route.current.key === routeKey && isCurrentHistoryEntry(routeKey)) saveCurrent()
      }, 160)
    }
    const scheduleFocusSave = () => {
      const routeKey = route.current.key
      if (focusFrame) cancelFrame(focusFrame)
      focusFrame = requestFrame(() => {
        focusFrame = 0
        if (route.current.key === routeKey && isCurrentHistoryEntry(routeKey)) saveCurrent()
      })
    }
    const saveBeforeAction = () => {
      clearPending()
      saveCurrent()
    }
    const readPopState = (event: PopStateEvent) => {
      clearPending()
      popTarget.current = { key: historyEntryKey(event.state), position: readViewPosition(event.state?.__embyView) }
    }
    window.addEventListener('scroll', scheduleScrollSave, { passive: true })
    window.addEventListener('popstate', readPopState)
    window.addEventListener('pagehide', saveBeforeAction)
    window.addEventListener('beforeunload', saveBeforeAction)
    document.addEventListener('focusin', scheduleFocusSave)
    document.addEventListener('click', saveBeforeAction, true)
    document.addEventListener('submit', saveBeforeAction, true)
    return () => {
      clearPending()
      if (scrollRestoration) window.history.scrollRestoration = scrollRestoration
      window.removeEventListener('scroll', scheduleScrollSave)
      window.removeEventListener('popstate', readPopState)
      window.removeEventListener('pagehide', saveBeforeAction)
      window.removeEventListener('beforeunload', saveBeforeAction)
      document.removeEventListener('focusin', scheduleFocusSave)
      document.removeEventListener('click', saveBeforeAction, true)
      document.removeEventListener('submit', saveBeforeAction, true)
    }
  }, [saveCurrent])

  useEffect(() => {
    if (!target) return
    const frame = requestFrame(() => restoreViewPosition(target))
    return () => cancelFrame(frame)
  }, [location.key, target])

  const backFromItem = useCallback((fallback: string) => {
    if (currentPosition.current > 0 && visited.current.has(currentPosition.current - 1)) navigate(-1)
    else navigate(fallback, { replace: true })
  }, [navigate])

  const backTo = useCallback((fallback: string) => {
    const previousPosition = currentPosition.current - 1
    if (previousPosition >= 0 && visited.current.has(previousPosition)
      && pathByPosition.current.get(previousPosition) === fallback) {
      navigate(-1)
    } else {
      navigate(fallback, { replace: true })
    }
  }, [navigate])

  const value = useMemo(() => ({ target, backFromItem, backTo }), [target, backFromItem, backTo])
  return <ViewHistoryContext.Provider value={value}>{children}</ViewHistoryContext.Provider>
}

export function useViewHistory(): ViewHistory {
  const context = useContext(ViewHistoryContext)
  if (!context) throw new Error('useViewHistory must be used within ViewHistoryProvider')
  return context
}
