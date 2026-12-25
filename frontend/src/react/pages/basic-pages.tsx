import { Archive, Copy, Eye, EyeOff, Film, Plus, RefreshCw, Trash2 } from 'lucide-react'
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { Link, useNavigate } from 'react-router-dom'
import type { MovieDto } from '../../api/contracts'
import { adminApi } from '../../api/admin'
import { catalogApi, type ResumeEntry } from '../../api/catalog'
import { mediaApi } from '../../api/media'
import { fmtTime, runStatuses, taskTypes } from '../../lib/format'
import { useAdminRead } from '../hooks/use-admin-read'
import { useBeforeUnload, useConfirmLeave } from '../hooks/use-confirm-leave'
import { usePageRequest } from '../hooks/use-page-request'
import { useAppRuntimeStore } from '../app-store'
import { useReactAuthStore } from '../auth-store'
import { useReactPlayerStore } from '../player-store'
import { useReactTasksStore } from '../tasks-store'
import { MediaCard } from '../media/MediaCard'
import { PageHeading, PageState } from './PageState'
import { FavoritesPage } from './FavoritesPage'
import './basic-pages.css'

export { FavoritesPage }

interface OverviewData {
  libraryCount: number
  successTotal: number
  status: { success: number; manual: number; pending: number; incompatible: number }
  resume: ResumeEntry[]
  latest: Awaited<ReturnType<typeof catalogApi.latest>>
}

function useToast() {
  return useAppRuntimeStore((state) => state.showToast)
}

function TaskErrorCell({ error }: { error?: string }) {
  const newline = error?.indexOf('\n') ?? -1
  const summary = newline < 0 ? error || '—' : error?.slice(0, newline) || '—'
  const detail = newline < 0 ? '' : error?.slice(newline + 1) || ''
  return <div className="react-task-error">
    <span>{summary}</span>
    {detail && <details><summary>查看失败明细</summary><pre>{detail}</pre></details>}
  </div>
}

function Shelf({ title, count, movies, tags, userdata, to, busy, onAction }: {
  title: string
  count: number
  movies: MovieDto[]
  tags?: Record<string, Record<string, string>>
  userdata?: Awaited<ReturnType<typeof catalogApi.resume>>[number]['userdata'][]
  to?: string
  busy?: Set<string>
  onAction: (kind: 'probe' | 'reread' | 'remove', id: number) => void
}) {
  const navigate = useNavigate()
  const play = useReactPlayerStore((state) => state.media)
  const administrator = useReactAuthStore((state) => state.user?.Policy.IsAdministrator === true)
  return <section className="miyabi-shelf" aria-label={title}>
    <div className="miyabi-shelf-head">
      <h2>{title} <small>({count})</small></h2>
      {to ? <Link className="react-primary-button" to={to}>查看全部</Link> : null}
    </div>
    <div className="react-overview-shelf">{movies.map((movie, index) => <MediaCard key={movie.id} movie={movie}
      tags={tags?.[movie.id]} userdata={userdata?.[index]} busy={busy} canManage={administrator}
      onOpen={(id) => navigate(`/item/${id}`)} onQuickPlay={() => play(movie)} onAction={onAction} />)}</div>
  </section>
}

export function OverviewPage() {
  const scope = usePageRequest()
  const toast = useToast()
  const tasks = useReactTasksStore((state) => state.revision)
  const scanProgress = useReactTasksStore((state) => state.progress)
  const scanVisible = useReactTasksStore((state) => state.visible)
  const scanKind = useReactTasksStore((state) => state.kind)
  const userId = useReactAuthStore((state) => state.user?.Id)
  const run = useReactTasksStore((state) => state.run)
  const busy = useReactTasksStore((state) => state.mutationBusy)
  const [data, setData] = useState<OverviewData>()
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [cardBusy, setCardBusy] = useState<Set<string>>(() => new Set())
  const cardBusyRef = useRef<Set<string>>(new Set())
  const load = useCallback(async () => {
    const request = scope.begin()
    setLoading(true)
    setError('')
    try {
      const [libraries, status, resume, latest] = await Promise.all([
        adminApi.libraries(request.signal), catalogApi.status(request.signal),
        catalogApi.resume(userId || 1, request.signal), catalogApi.latest(request.signal),
      ])
      if (request.isCurrent()) {
        const successTotal = latest.total > 0 ? latest.total : status.success
        setData({ libraryCount: libraries.total, successTotal, status, resume, latest })
      }
    } catch (cause) {
      if (request.isCurrent()) setError(cause instanceof Error ? cause.message : '无法读取档案状态')
    } finally { if (request.isCurrent()) setLoading(false) }
  }, [scope, userId])
  useEffect(() => { void load() }, [load, tasks])

  const handleCardAction = useCallback(async (kind: 'probe' | 'reread' | 'remove', id: number) => {
    const key = `${kind}:${id}`
    if (cardBusyRef.current.has(key)) return
    if (kind === 'remove' && !window.confirm('删除该影片的索引记录与对应文件？此操作不可撤销。')) return
    cardBusyRef.current.add(key)
    setCardBusy(new Set(cardBusyRef.current))
    try {
      if (kind === 'probe') {
        await mediaApi.probe(id)
        toast('媒体信息探测已完成')
      } else if (kind === 'reread') {
        await mediaApi.reread(id)
        toast('已重新读取 STRM 与 NFO')
      } else {
        await mediaApi.remove(id)
        toast('影片已删除')
      }
      await load()
    } catch (cause) {
      toast(cause instanceof Error ? cause.message : '操作失败', 'error')
    } finally {
      cardBusyRef.current.delete(key)
      setCardBusy(new Set(cardBusyRef.current))
    }
  }, [load, toast])

  const rows = useMemo(() => data ? ([
    ['已入库', data.status.success, 'success'], ['手动录入', data.status.manual, 'manual'],
    ['待补录', data.status.pending, 'pending'], ['不兼容源', data.status.incompatible, 'incompatible'],
  ] as const).filter(([, count]) => count > 0) : [], [data])

  return <div className="miyabi-page">
    <header className="miyabi-page-header is-inline">
      <div className="miyabi-page-header-copy">
        <h1>媒体库</h1>
        <p>最近加入、正在观看与档案入库总览</p>
      </div>
    </header>
    {data && <div className="react-page-stats">
      <Link className="react-page-stat is-link" to="/libraries"><span>媒体库</span><strong>{data.libraryCount}</strong><small>Emby 媒体库</small></Link>
      <Link className="react-page-stat is-link" to="/items?status=success"><span>已入库影片</span><strong>{data.successTotal}</strong><small>NFO 真源 · 可见于 Emby</small></Link>
      <Link className="react-page-stat is-link" to="/items?status=pending"><span>待补录</span><strong>{data.status.pending}</strong><small>缺少 NFO 元数据</small></Link>
      <Link className="react-page-stat is-link" to="/items?status=incompatible"><span>不兼容源</span><strong>{data.status.incompatible}</strong><small>扫描后重新归类</small></Link>
    </div>}
    <PageState loading={loading && !data} error={error} empty={false} retry={() => void load()} label="档案状态" />
    {data?.resume.length ? <Shelf title="继续观看" count={data.resume.length} movies={data.resume.map((entry) => entry.movie)}
      tags={Object.fromEntries(data.resume.map((entry) => [entry.movie.id, entry.tags ?? {}]))}
      userdata={data.resume.map((entry) => entry.userdata)} busy={cardBusy} onAction={(kind, id) => void handleCardAction(kind, id)} /> : null}
    {data?.latest.items.length ? <Shelf title="最新入库" count={data.latest.total} movies={data.latest.items}
      tags={data.latest.image_tags} userdata={data.latest.items.map((item) => data.latest.userdata?.[item.id])}
      to="/items?sort=datecreated&order=desc" busy={cardBusy} onAction={(kind, id) => void handleCardAction(kind, id)} /> : null}
    <section className="react-page-panel">
      <PageHeading title="档案状态" description="NFO 决定影片入库；播放时读取当前 .strm。" action={<div className="react-page-actions">
        <button className="react-icon-button" type="button" title="刷新" aria-label="刷新" disabled={loading} onClick={() => void load()}><RefreshCw size={16} /></button>
        <button className="react-primary-button" id="reindex" type="button" disabled={busy} onClick={() => void run('reindex')}><RefreshCw size={14} /><span>{busy && scanKind === 'reindex' ? '正在重建索引…' : '全量重建索引'}</span></button>
      </div>} />
      {(scanVisible || scanProgress?.running) && (
        <p className="react-page-banner" role="status">
          {scanKind === 'reindex' ? '全量重建索引' : '媒体库扫描'}
          {scanProgress?.total ? `：${scanProgress.done} / ${scanProgress.total}` : '正在进行中…'}
          {scanProgress?.current ? ` · ${scanProgress.current}` : ''}
        </p>
      )}
      {data && (rows.length ? <div className="react-page-table-wrap"><table><thead><tr><th scope="col">状态</th><th scope="col">数量</th></tr></thead><tbody>{rows.map(([label, count, status]) =>
        <tr key={status}><td><Link className={`react-page-status ${status}`} to={`/items?status=${status}`}>{label}</Link></td><td><Link to={`/items?status=${status}`}>{count}</Link></td></tr>)}</tbody></table></div>
        : <div className="react-overview-empty" role="status"><Archive size={32} aria-hidden="true" /><strong>档案为空</strong><small>添加媒体库并开始扫描。</small></div>)}
    </section>
  </div>
}

/**
 * 将敏感 API 密钥脱敏显示，仅保留首尾少量字符供核对，完整值需主动点击显示或复制。
 *
 * @param secret 原始密钥字符串。
 * @returns 脱敏后的掩码文本。
 */
function maskApiKey(secret: string): string {
  if (secret.length <= 8) return '••••••••'
  return `${secret.slice(0, 4)}••••••••${secret.slice(-4)}`
}

export function ApiKeysPage() {
  const { data, loading, error, load, active } = useAdminRead(adminApi.keys)
  const toast = useToast()
  const [name, setName] = useState('')
  const [submitting, setSubmitting] = useState(false)
  const [deleting, setDeleting] = useState<string>()
  const [revealedKeys, setRevealedKeys] = useState<Set<string>>(() => new Set())
  async function create(event: React.FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (submitting || !name.trim()) return
    setSubmitting(true)
    try {
      const created = await adminApi.createKey(name.trim())
      setName('')
      setRevealedKeys((current) => new Set(current).add(created.key))
      toast('密钥已创建')
      if (active()) await load()
    }
    catch (cause) { toast(cause instanceof Error ? cause.message : '创建失败', 'error') }
    finally { setSubmitting(false) }
  }
  async function copy(key: string) {
    try { await navigator.clipboard.writeText(key); toast('已复制密钥') }
    catch { toast('复制失败，请手动选择', 'error') }
  }
  function toggleReveal(key: string) {
    setRevealedKeys((current) => {
      const next = new Set(current)
      if (next.has(key)) next.delete(key)
      else next.add(key)
      return next
    })
  }
  async function remove(key: string) {
    if (deleting || !window.confirm('删除该 API 密钥？使用它的客户端将立即失效。')) return
    setDeleting(key)
    try { await adminApi.deleteKey(key); toast('密钥已删除'); if (active()) await load() }
    catch (cause) { toast(cause instanceof Error ? cause.message : '删除失败', 'error') }
    finally { setDeleting(undefined) }
  }
  return <div>
    <section className="react-page-panel"><PageHeading title="API 密钥" description={`共 ${data?.total ?? 0} 个 · 供脚本和第三方客户端调用 Emby API`} />
      <PageState loading={loading} error={error} empty={Boolean(data && !data.items.length)} retry={() => void load()} label="API 密钥" />
      {data?.items.length ? <div className="react-page-table-wrap"><table><thead><tr><th scope="col">名称</th><th scope="col">密钥</th><th scope="col">创建时间</th><th scope="col">操作</th></tr></thead><tbody>
        {data.items.map((key) => {
          const label = key.name?.trim() || '未命名密钥'
          const revealed = revealedKeys.has(key.key)
          return <tr key={key.key}><td>{key.name || '—'}</td><td className="react-page-mono" data-secret>{revealed ? key.key : maskApiKey(key.key)}</td><td className="react-page-mono">{fmtTime(key.created_at)}</td><td><div className="react-page-row-actions">
            <button className="react-icon-button" type="button" title={revealed ? '隐藏密钥' : '显示密钥'} aria-label={`${revealed ? '隐藏' : '显示'} ${label}`} onClick={() => toggleReveal(key.key)}>{revealed ? <EyeOff size={15} /> : <Eye size={15} />}</button>
            <button className="react-icon-button" type="button" title="复制密钥" aria-label={`复制 ${label}`} onClick={() => void copy(key.key)}><Copy size={15} /></button>
            <button className="react-icon-button danger" type="button" title="删除密钥" aria-label={`删除 ${label}`} disabled={deleting === key.key} onClick={() => void remove(key.key)}><Trash2 size={15} /></button>
          </div></td></tr>
        })}
      </tbody></table></div> : null}
    </section>
    <section className="react-page-panel"><PageHeading title="创建密钥" description="密钥只用于 API 客户端，请按最小权限保管。" />
      <form className="react-page-form" onSubmit={(event) => void create(event)}>
        <label className="react-page-field">名称<input value={name} onChange={(event) => setName(event.currentTarget.value)} placeholder="如：媒体客户端" required maxLength={120} /></label>
        <div className="react-page-footer"><button className="react-primary-button" disabled={submitting}><Plus size={14} /><span>{submitting ? '正在创建…' : '创建密钥'}</span></button></div>
      </form>
    </section>
  </div>
}

export function TasksPage() {
  const { data, loading, error, load } = useAdminRead(adminApi.tasks)
  const revision = useReactTasksStore((state) => state.revision)
  const initialRevision = useRef(revision)
  const busy = useReactTasksStore((state) => state.mutationBusy)
  const scanProgress = useReactTasksStore((state) => state.progress)
  const scanKind = useReactTasksStore((state) => state.kind)
  const probeProgress = useReactTasksStore((state) => state.probe.progress)
  const scrapeProgress = useReactTasksStore((state) => state.scrape.progress)
  const run = useReactTasksStore((state) => state.run)
  useEffect(() => {
    if (revision === initialRevision.current) return
    initialRevision.current = revision
    void load()
  }, [revision, load])
  const liveRunning = Boolean(data?.running || busy || scanProgress?.running || probeProgress?.running || scrapeProgress?.running)
  useEffect(() => {
    if (!data?.running && !busy) return
    const timer = window.setTimeout(() => {
      if (document.visibilityState !== 'hidden' && !loading) void load()
    }, 2500)
    return () => window.clearTimeout(timer)
  }, [busy, data, load, loading])
  return <section className="react-page-panel"><PageHeading title="任务日志" description="后台任务继续在服务端执行，可在此查看最近状态。" action={<div className="react-page-actions">
    <button className="react-icon-button" type="button" title="刷新任务" aria-label="刷新任务" disabled={loading} onClick={() => void load()}><RefreshCw size={16} /></button>
    <button id="task-scan" className="react-primary-button" type="button" disabled={busy} onClick={() => void run()}><Film size={14} /><span>{scanProgress?.running ? '扫描进行中…' : '立即扫描'}</span></button>
  </div>} />
    {liveRunning && <p className="react-page-banner warning" role="status">
      {scanProgress?.running
        ? `${scanKind === 'reindex' ? '全量重建索引' : '媒体库扫描'}进行中${scanProgress.total ? `（${scanProgress.done}/${scanProgress.total}）` : '…'}${scanProgress.current ? ` · ${scanProgress.current}` : ''}`
        : scrapeProgress?.running
          ? `批量刮削进行中${scrapeProgress.total ? `（${scrapeProgress.done}/${scrapeProgress.total}）` : '…'}${scrapeProgress.current ? ` · ${scrapeProgress.current}` : ''}`
          : probeProgress?.running
            ? `媒体探测进行中${probeProgress.total ? `（${probeProgress.done}/${probeProgress.total}）` : '…'}${probeProgress.current ? ` · ${probeProgress.current}` : ''}`
            : '有任务正在进行中。'}
    </p>}
    <PageState loading={loading && !data} error={error} empty={Boolean(data && !data.items.length)} retry={() => void load()} label="任务记录" />
    {data?.items.length ? <div className="react-page-table-wrap"><table><thead><tr><th scope="col">类型</th><th scope="col">状态</th><th scope="col">开始时间</th><th scope="col">结束时间</th><th scope="col">错误</th></tr></thead><tbody>
      {data.items.map((task) => <tr key={task.id}><td>{taskTypes[task.type] || task.type}</td><td><span className={`react-page-status ${task.status}`}>{runStatuses[task.status] || task.status}</span></td><td className="react-page-mono">{fmtTime(task.started_at)}</td><td className="react-page-mono">{fmtTime(task.ended_at)}</td><td><TaskErrorCell error={task.error} /></td></tr>)}
    </tbody></table></div> : null}
  </section>
}

export function ProbePage() {
  const { data, loading, error, load, active } = useAdminRead(adminApi.probes)
  const toast = useToast()
  const [clearing, setClearing] = useState(false)
  async function clear() {
    if (clearing || !window.confirm('清空全部未知接口探针记录？')) return
    setClearing(true)
    try { await adminApi.clearProbes(); toast('探针记录已清空'); if (active()) await load() }
    catch (cause) { toast(cause instanceof Error ? cause.message : '清空失败', 'error') }
    finally { setClearing(false) }
  }
  return <section className="react-page-panel"><PageHeading title="未知接口探针" description="记录客户端发来但本服务尚未注册的 Emby 请求，上限 1000 条。" action={<button className="react-detail-action" id="clear-probes" type="button" disabled={clearing} onClick={() => void clear()}><Trash2 size={14} /><span>清空记录</span></button>} />
    <PageState loading={loading} error={error} empty={Boolean(data && !data.items.length)} retry={() => void load()} label="探针记录" />
    {data?.items.length ? <div className="react-page-table-wrap"><table><thead><tr><th scope="col">方法</th><th scope="col">路径</th><th scope="col">时间</th></tr></thead><tbody>{data.items.map((item) =>
      <tr key={item.id}><td><span className="react-page-status">{item.method}</span></td><td className="react-page-mono">{item.path}</td><td>{fmtTime(item.created_at)}</td></tr>)}</tbody></table></div> : null}
  </section>
}

const manualInitial = { title: '', number: '', year: '', original_title: '', source_path: '', source_url: '', plot: '', genres: '', tags: '', studios: '' }

export function ManualPage() {
  const toast = useToast()
  const [fields, setFields] = useState(manualInitial)
  const [formError, setFormError] = useState('')
  const [submitting, setSubmitting] = useState(false)
  const dirty = useMemo(() => Object.values(fields).some((value) => value.trim() !== ''), [fields])
  useConfirmLeave(dirty, '放弃未提交的手动补录草稿？', submitting)
  useBeforeUnload(dirty)
  async function submit(event: React.FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (submitting) return
    setSubmitting(true)
    setFormError('')
    try { await adminApi.manual((await import('../../lib/manual')).manualPayload(fields)); toast(`「${fields.title}」已入库`); setFields(manualInitial) }
    catch (cause) { setFormError(cause instanceof Error ? cause.message : '补录失败') }
    finally { setSubmitting(false) }
  }
  const update = (key: keyof typeof manualInitial) => (event: React.ChangeEvent<HTMLInputElement | HTMLTextAreaElement>) => {
    const value = event.currentTarget.value
    setFields(previous => ({ ...previous, [key]: value }))
  }
  return <section className="react-page-panel">
    <PageHeading title="手动补录" description="登记一条 http(s) 直链，写入 .strm 和 NFO 后进入 Emby。" />
    <form id="manual-form" className="react-page-form" onSubmit={(event) => void submit(event)}>
      <label className="react-page-field">标题 *<input id="m-title" value={fields.title} onChange={update('title')} required /></label>
      <label className="react-page-field">番号<input id="m-number" value={fields.number} onChange={update('number')} placeholder="如 ABF-018" /></label>
      <label className="react-page-field">年份<input id="m-year" type="number" min="1900" max="2100" value={fields.year} onChange={update('year')} /></label>
      <label className="react-page-field full">原名<input id="m-original" value={fields.original_title} onChange={update('original_title')} /></label>
      <label className="react-page-field full">.strm 目标路径 *<input id="m-path" value={fields.source_path} onChange={update('source_path')} placeholder="服务器上的 .strm 绝对路径" required /></label>
      <label className="react-page-field full">媒体直链（http/https）*<input id="m-url" type="url" value={fields.source_url} onChange={update('source_url')} placeholder="https://…/video.mp4" required /></label>
      <label className="react-page-field full">简介<textarea id="m-plot" rows={4} value={fields.plot} onChange={update('plot')} /></label>
      <label className="react-page-field">类型（逗号分隔）<input id="m-genres" value={fields.genres} onChange={update('genres')} /></label>
      <label className="react-page-field">标签（逗号分隔）<input id="m-tags" value={fields.tags} onChange={update('tags')} /></label>
      <label className="react-page-field">制作商<input id="m-studios" value={fields.studios} onChange={update('studios')} /></label>
      {formError && <p className="react-page-banner danger" role="alert">{formError}</p>}
      <div className="react-page-footer"><button id="manual-submit" className="react-primary-button" disabled={submitting}><Plus size={14} /><span>{submitting ? '正在写入…' : '写入并入库'}</span></button>
        <span className="react-page-muted">目标路径须位于已启用的目录媒体库内。</span></div>
    </form>
  </section>
}
