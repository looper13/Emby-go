import {
  Activity, CirclePlus, Clock3, Folder, KeyRound, Radar, Settings, Sparkles, UserRound, Users,
} from 'lucide-react'
import { Suspense } from 'react'
import { NavLink, Outlet, useLocation } from 'react-router-dom'
import { AppLoading } from '../AppLoading'
import { useReactAuthStore } from '../auth-store'
import './settings-shell.css'

const SETTINGS_NAV = [
  { to: '/settings', label: '常规设置', icon: Settings, adminOnly: true },
  { to: '/libraries', label: '媒体库', icon: Folder, adminOnly: true },
  { to: '/manual', label: '手动补录', icon: CirclePlus, adminOnly: true },
  { to: '/scrape', label: '刮削', icon: Sparkles, adminOnly: true },
  { to: '/scheduled', label: '计划任务', icon: Clock3, adminOnly: true },
  { to: '/tasks', label: '任务日志', icon: Activity, adminOnly: true },
  { to: '/probe', label: '接口探针', icon: Radar, adminOnly: true },
  { to: '/apikeys', label: 'API 密钥', icon: KeyRound, adminOnly: true },
  { to: '/users', label: '用户管理', icon: Users, adminOnly: true },
  { to: '/account', label: '我的账号', icon: UserRound, adminOnly: false },
] as const

export function SettingsShell() {
  const location = useLocation()
  const administrator = useReactAuthStore((state) => state.user?.Policy.IsAdministrator === true)
  const items = SETTINGS_NAV.filter((item) => administrator || !item.adminOnly)

  return (
    <div className="miyabi-page">
      <header className="miyabi-page-header">
        <div className="miyabi-page-header-copy">
          <h1>{administrator ? '设置' : '我的账号'}</h1>
          <p>{administrator ? '管理应用选项、媒体库、刮削与系统任务' : '管理登录凭据与媒体库访问权限'}</p>
        </div>
      </header>

      <div className="miyabi-settings-layout">
        {items.length > 1 && (
          <nav className="miyabi-settings-nav" aria-label="设置导航">
            {items.map((item) => {
              const Icon = item.icon
              const active = location.pathname === item.to
              return (
                <NavLink
                  key={item.to}
                  to={item.to}
                  aria-current={active ? 'page' : undefined}
                  className={`miyabi-settings-nav-item${active ? ' is-active' : ''}`}
                >
                  <Icon size={16} aria-hidden="true" />
                  <span>{item.label}</span>
                </NavLink>
              )
            })}
          </nav>
        )}
        <div className="miyabi-settings-content">
          <Suspense fallback={<AppLoading />}><Outlet /></Suspense>
        </div>
      </div>
    </div>
  )
}
