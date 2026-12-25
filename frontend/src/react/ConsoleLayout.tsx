import {
  Clapperboard, Compass, Film, Heart, Image, ImageOff, LoaderCircle, LogOut,
  Moon, PanelLeft, Search, Settings, Sun, UserRound, Users, X,
} from 'lucide-react'
import type { ReactNode } from 'react'
import { lazy, Suspense, useEffect, useRef, useState } from 'react'
import { Link, NavLink, Outlet, useLocation, useNavigate } from 'react-router-dom'
import { AppLoading } from './AppLoading'
import { useReactAuthStore } from './auth-store'
import { useAppRuntimeStore } from './app-store'
import { useReactPreferencesStore } from './preferences-store'
import { useReactTasksStore } from './tasks-store'
import { useThemeStore } from './theme-store'
import './console-layout.css'

const GlobalSearchDialog = lazy(() =>
  import('./GlobalSearchDialog').then((module) => ({ default: module.GlobalSearchDialog })),
)

const ADMIN_SETTINGS_PAGES = new Set([
  'settings',
  'libraries',
  'manual',
  'scrape',
  'scheduled',
  'tasks',
  'probe',
  'apikeys',
  'users',
  'account',
])

const links = [
  { page: 'overview', label: '媒体库', icon: Film, adminOnly: true },
  { page: 'items', label: '影片', icon: Clapperboard },
  { page: 'actors', label: '演员', icon: Users, adminOnly: true },
  { page: 'favorites', label: '收藏', icon: Heart },
  { page: 'r18', label: '探索', icon: Compass },
  { page: 'settings', label: '设置', icon: Settings, adminOnly: true },
  { page: 'account', label: '我的账号', icon: UserRound, memberOnly: true },
] as const

/**
 * 顶栏后台任务进度胶囊：仅订阅活动任务的进度字段，向管理员实时展示扫描、探测或刮削进度。
 *
 * @returns 当存在可见的扫描/探测/刮削任务时返回跳转到 `/tasks` 的进度胶囊，否则返回 `null`。
 */
function TaskProgressPill() {
  const administrator = useReactAuthStore((state) => state.user?.Policy.IsAdministrator === true)
  const scanVisible = useReactTasksStore((state) => state.visible)
  const scanSubmitting = useReactTasksStore((state) => state.submitting)
  const scanKind = useReactTasksStore((state) => state.kind)
  const scanProgress = useReactTasksStore((state) => state.progress)
  const probeVisible = useReactTasksStore((state) => state.probe.visible)
  const probeSubmitting = useReactTasksStore((state) => state.probe.submitting)
  const probeProgress = useReactTasksStore((state) => state.probe.progress)
  const scrapeVisible = useReactTasksStore((state) => state.scrape.visible)
  const scrapeSubmitting = useReactTasksStore((state) => state.scrape.submitting)
  const scrapeProgress = useReactTasksStore((state) => state.scrape.progress)

  if (!administrator) return null

  let label = ''
  let running = false
  if (scanSubmitting || scanVisible || scanProgress?.running) {
    const prefix = scanKind === 'reindex' ? '重建索引' : '扫描'
    const done = scanProgress?.done ?? 0
    const total = scanProgress?.total ?? 0
    running = scanSubmitting || Boolean(scanProgress?.running)
    label = total > 0 ? `${prefix} ${done}/${total}` : running ? `${prefix}进行中…` : `${prefix}完成`
  } else if (scrapeSubmitting || scrapeVisible || scrapeProgress?.running) {
    const done = scrapeProgress?.done ?? 0
    const total = scrapeProgress?.total ?? 0
    running = scrapeSubmitting || Boolean(scrapeProgress?.running)
    label = total > 0 ? `刮削 ${done}/${total}` : running ? '刮削进行中…' : '刮削完成'
  } else if (probeSubmitting || probeVisible || probeProgress?.running) {
    const done = probeProgress?.done ?? 0
    const total = probeProgress?.total ?? 0
    running = probeSubmitting || Boolean(probeProgress?.running)
    label = total > 0 ? `探测 ${done}/${total}` : running ? '探测进行中…' : '探测完成'
  }

  if (!label) return null
  return (
    <Link className={`react-task-pill${running ? ' is-running' : ''}`} to="/tasks" role="status" aria-live="polite" title="查看任务日志">
      {running ? <LoaderCircle size={14} aria-hidden="true" /> : null}
      <span>{label}</span>
    </Link>
  )
}

export function ConsoleLayout() {
  const location = useLocation()
  const navigate = useNavigate()
  const user = useReactAuthStore((state) => state.user)
  const submitting = useReactAuthStore((state) => state.submitting)
  const logout = useReactAuthStore((state) => state.logout)
  const administrator = user?.Policy.IsAdministrator === true
  const collapsed = useReactPreferencesStore((state) => state.sidebarCollapsed)
  const hideImages = useReactPreferencesStore((state) => state.hideImages)
  const toggleSidebar = useReactPreferencesStore((state) => state.toggleSidebar)
  const toggleHideImages = useReactPreferencesStore((state) => state.toggleHideImages)
  const theme = useThemeStore((state) => state.theme)
  const toggleTheme = useThemeStore((state) => state.toggle)
  const showToast = useAppRuntimeStore((state) => state.showToast)
  const [searchOpen, setSearchOpen] = useState(false)
  const [mobileNavOpen, setMobileNavOpen] = useState(false)
  const mobileDrawerRef = useRef<HTMLElement>(null)

  const visibleLinks = links.filter((entry) => {
    if ('adminOnly' in entry && entry.adminOnly) return administrator
    if ('memberOnly' in entry && entry.memberOnly) return !administrator
    return true
  })

  const currentPage = location.pathname.split('/')[1] || 'items'
  const isRouteActive = (page: string) => {
    if (page === 'settings' && administrator) return ADMIN_SETTINGS_PAGES.has(currentPage)
    if (page === 'items') return currentPage === 'items' || currentPage === 'item'
    return currentPage === page
  }

  useEffect(() => {
    setMobileNavOpen(false)
  }, [location.pathname, location.search])

  useEffect(() => {
    if (!mobileNavOpen) return
    const previousOverflow = document.body.style.overflow
    const previousFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null
    document.body.style.overflow = 'hidden'
    const first = mobileDrawerRef.current?.querySelector<HTMLElement>('button, a[href]')
    first?.focus()

    const onKey = (event: KeyboardEvent) => {
      if (event.defaultPrevented || document.getElementById('global-search-dialog')) return
      if (event.key === 'Escape') {
        event.preventDefault()
        setMobileNavOpen(false)
        return
      }
      if (event.key !== 'Tab' || !mobileDrawerRef.current) return
      const focusable = Array.from(mobileDrawerRef.current.querySelectorAll<HTMLElement>(
        'button, a[href], input, select, [tabindex]:not([tabindex="-1"])',
      )).filter((element) => !element.hasAttribute('disabled') && element.tabIndex >= 0)
      const head = focusable[0]
      const tail = focusable.at(-1)
      if (event.shiftKey && (document.activeElement === head || !mobileDrawerRef.current.contains(document.activeElement))) {
        event.preventDefault()
        tail?.focus()
      } else if (!event.shiftKey && (document.activeElement === tail || !mobileDrawerRef.current.contains(document.activeElement))) {
        event.preventDefault()
        head?.focus()
      }
    }
    window.addEventListener('keydown', onKey)
    return () => {
      window.removeEventListener('keydown', onKey)
      document.body.style.overflow = previousOverflow
      queueMicrotask(() => {
        if (previousFocus?.isConnected) previousFocus.focus({ preventScroll: true })
      })
    }
  }, [mobileNavOpen])

  useEffect(() => {
    function handleGlobalKey(event: KeyboardEvent) {
      if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === 'k' && !event.isComposing) {
        if (document.getElementById('player-overlay') || document.getElementById('scrape-overlay') || document.getElementById('artwork-overlay')) return
        event.preventDefault()
        setSearchOpen((open) => !open)
      }
    }
    window.addEventListener('keydown', handleGlobalKey)
    return () => window.removeEventListener('keydown', handleGlobalKey)
  }, [])

  async function signOut() {
    try {
      await logout()
      if (!useReactAuthStore.getState().token) navigate('/login', { replace: true })
    } catch (cause) {
      showToast(cause instanceof Error ? cause.message : '退出失败，请重试', 'error')
    }
  }

  function navigationMenu() {
    return (
      <nav className="react-console-nav" aria-label="主导航">
        {visibleLinks.map((entry) => {
          const Icon = entry.icon
          const active = isRouteActive(entry.page)
          return (
            <NavLink
              key={entry.page}
              className={`react-nav-link${active ? ' is-active' : ''}`}
              to={`/${entry.page}`}
              title={entry.label}
              aria-label={entry.label}
              aria-current={active ? 'page' : undefined}
            >
              <Icon size={16} strokeWidth={1.9} aria-hidden="true" />
              <span>{entry.label}</span>
            </NavLink>
          )
        })}
      </nav>
    )
  }

  function brandBlock(children?: ReactNode) {
    return (
      <div className="react-console-brand">
        <Link className="react-console-brand-link" to={administrator ? '/overview' : '/items'}>
          <span className="react-console-brand-title">Emby-go</span>
        </Link>
        {children}
      </div>
    )
  }

  function userFooter() {
    return (
      <footer className="react-console-user">
        <Link className="react-user-profile" to="/account" title="我的账号">
          <span className="react-user-avatar" aria-hidden="true">{user?.Name?.slice(0, 1).toUpperCase() || 'U'}</span>
          <span className="react-user-copy">
            <strong>{user?.Name || '用户'}</strong>
            <small>{administrator ? '管理员' : '成员'}</small>
          </span>
        </Link>
        <button
          className="react-icon-button"
          type="button"
          title="退出登录"
          aria-label="退出登录"
          disabled={submitting}
          onClick={() => void signOut()}
        >
          <LogOut size={16} />
        </button>
      </footer>
    )
  }

  return (
    <div className="react-console" data-sidebar-collapsed={collapsed}>
      <aside className="react-console-sidebar" aria-label="侧边栏">
        {brandBlock()}
        {navigationMenu()}
        {userFooter()}
      </aside>

      <div className="react-console-inset">
        <div className="react-console-body">
          <header className="react-console-topbar">
            <div className="react-console-topbar-left">
              <button
                className="react-icon-button react-mobile-menu"
                type="button"
                title="打开导航"
                aria-label="打开导航"
                aria-expanded={mobileNavOpen}
                onClick={() => setMobileNavOpen(true)}
              >
                <PanelLeft size={17} />
              </button>
              <button
                className="react-icon-button react-sidebar-toggle"
                type="button"
                title={collapsed ? '展开侧栏' : '收起侧栏'}
                aria-label={collapsed ? '展开侧栏' : '收起侧栏'}
                onClick={toggleSidebar}
              >
                <PanelLeft size={17} />
              </button>
              <span className="react-topbar-separator" aria-hidden="true" />
              <button
                className="react-console-search-trigger"
                type="button"
                title="全局搜索 (Ctrl + K)"
                aria-label="全局搜索 (Ctrl + K)"
                aria-haspopup="dialog"
                aria-expanded={searchOpen}
                onClick={() => setSearchOpen(true)}
              >
                <Search size={15} aria-hidden="true" />
                <span>搜索</span>
                <span className="react-search-kbd">
                  <kbd>Ctrl</kbd>
                  <kbd>K</kbd>
                </span>
              </button>
            </div>

            <div className="react-console-actions">
              <TaskProgressPill />
              <button
                className={`react-outline-icon-button${hideImages ? ' is-selected' : ''}`}
                type="button"
                title={hideImages ? '显示媒体图片' : '隐藏媒体图片'}
                aria-label={hideImages ? '显示媒体图片' : '隐藏媒体图片'}
                onClick={toggleHideImages}
              >
                {hideImages ? <ImageOff size={16} /> : <Image size={16} />}
              </button>
              <button
                className="react-outline-icon-button"
                type="button"
                title={theme === 'dark' ? '切换为浅色模式' : '切换为深色模式'}
                aria-label={theme === 'dark' ? '切换为浅色模式' : '切换为深色模式'}
                onClick={toggleTheme}
              >
                {theme === 'dark' ? <Sun size={16} /> : <Moon size={16} />}
              </button>
            </div>
          </header>

          <main className="react-console-content" id="content">
            <Suspense fallback={<AppLoading />}><Outlet /></Suspense>
          </main>
        </div>
      </div>

      {mobileNavOpen && (
        <div className="react-mobile-drawer">
          <button
            className="react-mobile-drawer-scrim"
            type="button"
            aria-label="关闭导航"
            onClick={() => setMobileNavOpen(false)}
          />
          <aside ref={mobileDrawerRef} className="react-mobile-drawer-panel" role="dialog" aria-modal="true" aria-label="站点导航">
            {brandBlock(
              <button
                className="react-icon-button"
                type="button"
                title="关闭导航"
                aria-label="关闭导航"
                onClick={() => setMobileNavOpen(false)}
              >
                <X size={17} />
              </button>,
            )}
            {navigationMenu()}
            {userFooter()}
          </aside>
        </div>
      )}

      <nav className="react-mobile-nav" aria-label="移动端导航" data-admin={administrator}>
        {(administrator ? (['overview', 'items', 'r18', 'settings'] as const) : (['items', 'r18', 'favorites', 'account'] as const)).map((page) => {
          const entry = links.find((link) => link.page === page)!
          const Icon = entry.icon
          const active = isRouteActive(page)
          return (
            <NavLink key={page} to={`/${page}`} aria-current={active ? 'page' : undefined}>
              <Icon size={18} aria-hidden="true" />
              <span>{entry.label}</span>
            </NavLink>
          )
        })}
      </nav>
      {searchOpen && (
        <Suspense fallback={null}>
          <GlobalSearchDialog open={searchOpen} onClose={() => setSearchOpen(false)} />
        </Suspense>
      )}
    </div>
  )
}
