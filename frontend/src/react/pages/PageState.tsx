import { AlertCircle, LoaderCircle, RefreshCw } from 'lucide-react'
import type { ReactNode } from 'react'

export function PageState({ loading, error, empty, retry, label = '数据' }: {
  loading: boolean
  error: string
  empty: boolean
  retry: () => void
  label?: string
}) {
  if (loading) return <p className="react-page-state" role="status"><LoaderCircle size={17} aria-hidden="true" />正在读取 {label}…</p>
  if (error) return <div className="react-page-state react-page-error" role="alert"><AlertCircle size={17} aria-hidden="true" /><span>{error}</span><button className="react-icon-button" type="button" title="重试" aria-label="重试" onClick={retry}><RefreshCw size={16} aria-hidden="true" /></button></div>
  if (empty) return <p className="react-page-state react-page-state-empty" role="status">暂无 {label}</p>
  return null
}

/** 页面头：标题在左、操作在右，底部一条细分隔线（Emby 控制台页面头范式）。 */
export function PageHeading({ title, description, action, eyebrow }: {
  title: string
  description?: string
  action?: ReactNode
  eyebrow?: ReactNode
}) {
  return <header className="react-page-heading"><div>{eyebrow ? <p className="react-page-eyebrow">{eyebrow}</p> : null}<h2>{title}</h2>{description && <p>{description}</p>}</div>{action}</header>
}
