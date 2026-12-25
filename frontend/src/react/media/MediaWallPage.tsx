import { Film, Grid2X2, Layers3, Shuffle, Tv } from 'lucide-react'
import { memo, useCallback, useEffect, useMemo, useRef, useState, type ComponentProps } from 'react'
import { useLocation, useNavigate } from 'react-router-dom'
import { catalogApi } from '../../api/catalog'
import type { LibraryDto, MovieDto } from '../../api/contracts'
import { mediaApi } from '../../api/media'
import { entityParams, probeSummary, statusText } from '../../lib/media'
import { usePageRequest } from '../hooks/use-page-request'
import { useAppRuntimeStore } from '../app-store'
import { useReactAuthStore } from '../auth-store'
import { useReactMediaWallStore, WALL_PAGE_SIZE } from '../media-wall-store'
import { useReactPlayerStore } from '../player-store'
import { useReactPreferencesStore } from '../preferences-store'
import { useReactTasksStore } from '../tasks-store'
import { saveViewPosition, useViewHistory } from '../view-history'
import { favoriteEntityId, favoritesApi, type FavoriteItem } from '../../api/favorites'
import { MediaCard } from './MediaCard'
import { FavoriteToggleButton } from './FavoriteToggleButton'
import { TelevisionBrowser } from './TelevisionBrowser'
import { WallFilters } from './WallFilters'
import './media-wall.css'

const emptyLibraries: LibraryDto[] = []

type WallCardProps = Omit<ComponentProps<typeof MediaCard>, 'tags' | 'userdata'>

const WallCard = memo(function WallCard({ movie, ...actions }: WallCardProps) {
  const id = String(movie.id)
  const tags = useReactMediaWallStore((state) => state.imageTags[id])
  const userdata = useReactMediaWallStore((state) => state.userdata[id])
  return <MediaCard movie={movie} tags={tags} userdata={userdata} {...actions} />
})

const WallGrid = memo(function WallGrid({ items, busy, ...actions }: Omit<WallCardProps, 'movie'> & { items: MovieDto[] }) {
  return <div className="react-wall-grid" aria-label="影片列表">
    {items.map((movie) => <WallCard key={movie.id} movie={movie} {...actions}
      busy={busy?.size && (busy.has(`probe:${movie.id}`) || busy.has(`reread:${movie.id}`) || busy.has(`remove:${movie.id}`)) ? busy : undefined} />)}
  </div>
})

function apiQuery(locationSearch: string) {
  const query = new URLSearchParams(locationSearch)
  query.delete('limit')
  query.delete('offset')
  query.delete('tv_series')
  query.delete('tv_season')
  return query
}

function isTelevisionView(library: LibraryDto | undefined, query: URLSearchParams) {
  return (library?.Type === 'tvshows' || library?.Type === 'mixed') && query.get('view') !== 'index'
    && !query.get('media_type')
    && !query.get('status') && !entityParams.some(([key]) => query.get(key)) && !query.get('scrape') && query.get('favorite') !== 'true'
}

function wallQuery(queryKey: string, library: LibraryDto | undefined) {
  const params = new URLSearchParams(queryKey)
  if (library?.Type === 'mixed' && isTelevisionView(library, params)) params.set('media_type', 'Movie')
  return params
}

export function MediaWallPage() {
  const location = useLocation()
  const navigate = useNavigate()
  const history = useViewHistory()
  const scope = usePageRequest()
  const query = useMemo(() => new URLSearchParams(location.search), [location.search])
  const queryKey = useMemo(() => apiQuery(location.search).toString(), [location.search])
  const [entityFavorite, setEntityFavorite] = useState<FavoriteItem | null>(null)
  const [pageReady, setPageReady] = useState(false)
  const [pageError, setPageError] = useState('')
  const [retryToken, setRetryToken] = useState(0)
  const [search, setSearch] = useState(query.get('search') || '')
  const [randomPlaying, setRandomPlaying] = useState(false)
  const busyRef = useRef(new Set<string>())
  const [busy, setBusy] = useState(busyRef.current)
  const requestRef = useRef<ReturnType<typeof scope.begin> | null>(null)
  const directoryRequest = useRef<AbortController>(null)
  const searchTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined)
  const randomController = useRef<AbortController | null>(null)
  const moreRef = useRef<HTMLDivElement>(null)
  const activeRef = useRef(true)
  const locationRef = useRef(`${location.pathname}${location.search}`)
  locationRef.current = `${location.pathname}${location.search}`

  const libraries = useReactMediaWallStore((state) => state.libraries) ?? emptyLibraries
  const librariesRevision = useReactMediaWallStore((state) => state.librariesRevision)
  const readLibraries = useReactMediaWallStore((state) => state.readLibraries)
  const items = useReactMediaWallStore((state) => state.items)
  const total = useReactMediaWallStore((state) => state.total)
  const loading = useReactMediaWallStore((state) => state.loading)
  const refreshing = useReactMediaWallStore((state) => state.refreshing)
  const refreshError = useReactMediaWallStore((state) => state.refreshError)
  const done = useReactMediaWallStore((state) => state.done)
  const wallError = useReactMediaWallStore((state) => state.error)
  const wallPrepare = useReactMediaWallStore((state) => state.prepare)
  const wallLoadMore = useReactMediaWallStore((state) => state.loadMore)
  const wallRefresh = useReactMediaWallStore((state) => state.refresh)
  const wallPatchItem = useReactMediaWallStore((state) => state.patchItem)
  const wallRemoveItem = useReactMediaWallStore((state) => state.removeItem)
  const wallCancel = useReactMediaWallStore((state) => state.cancel)
  const markDirty = useReactMediaWallStore((state) => state.markDirty)

  const user = useReactAuthStore((state) => state.user)
  const token = useReactAuthStore((state) => state.token)
  const administrator = user?.Policy.IsAdministrator === true
  const playerMedia = useReactPlayerStore((state) => state.media)
  const showToast = useAppRuntimeStore((state) => state.showToast)
  const revision = useReactTasksStore((state) => state.revision)
  const probe = useReactTasksStore((state) => state.probe)
  const mutationBusy = useReactTasksStore((state) => state.mutationBusy)
  const cardSize = useReactPreferencesStore((state) => state.cardSize)
  const setCardSize = useReactPreferencesStore((state) => state.setCardSize)

  const libraryID = query.get('library_id') || ''
  const library = libraries.find((item) => String(item.Id) === libraryID)
  const activeEntity = entityParams.map(([key, label]) => ({ key, label, value: query.get(key) || '' })).find((item) => item.value)
  const televisionLibrary = library?.Type === 'tvshows' || library?.Type === 'mixed'
  const browseTelevision = isTelevisionView(library, query)
  const showWall = (!libraryID || Boolean(library)) && (!browseTelevision || library?.Type !== 'tvshows')
  const scopeLabel = [library?.Name, activeEntity ? `${activeEntity.label}：${activeEntity.value}` : '', statusText[query.get('status') || ''] || '']
    .filter(Boolean).join(' · ')
  const emptySubject = activeEntity ? `「${activeEntity.value}」的影片` : library ? `「${library.Name}」的影片` : '影片'
  const emptyTitle = query.get('status')
    ? `没有 ${statusText[query.get('status') || ''] || query.get('status')} 的${emptySubject}`
    : `没有符合条件的${emptySubject}`

  useEffect(() => {
    setSearch(query.get('search') || '')
  }, [location.search])

  useEffect(() => {
    let active = true
    setEntityFavorite(null)
    if (!activeEntity) return () => { active = false }
    const controller = new AbortController()
    void favoritesApi.item(favoriteEntityId(activeEntity.key, activeEntity.value), controller.signal)
      .then((favorite) => { if (active) setEntityFavorite(favorite) })
      .catch(() => {})
    return () => { active = false; controller.abort() }
  }, [activeEntity?.key, activeEntity?.value])

  useEffect(() => {
    activeRef.current = true
    return () => { activeRef.current = false }
  }, [])

  useEffect(() => () => {
    clearTimeout(searchTimer.current)
    randomController.current?.abort()
  }, [])

  useEffect(() => {
    const current = new AbortController()
    directoryRequest.current = current
    return () => current.abort()
  }, [token, librariesRevision])

  useEffect(() => {
    const current = scope.begin()
    requestRef.current = current
    const viewTarget = history.target
    const directory = directoryRequest.current
    if (!token || !directory) return
    const isCurrent = () => current.isCurrent() && useReactAuthStore.getState().token === token
      && useReactMediaWallStore.getState().librariesRevision === librariesRevision
    setPageReady(false)
    setPageError('')
    let restoreFrame = 0

    async function enter(directorySignal: AbortSignal) {
      try {
        const state = useReactMediaWallStore.getState()
        const knownLibrary = state.libraries?.find((item) => String(item.Id) === libraryID)
        const canRestoreKnownLibrary = knownLibrary && knownLibrary.SourceType !== 'avdb_javdb'
          && state.loadedAt > 0 && state.queryKey === wallQuery(queryKey, knownLibrary).toString()
        const directoryRead = readLibraries(directorySignal)
        const selected = !libraryID || canRestoreKnownLibrary ? knownLibrary
          : (await directoryRead).find((item) => String(item.Id) === libraryID)
        if (!isCurrent()) return
        if (selected?.SourceType === 'avdb_javdb') {
          const destination = new URLSearchParams({ library_id: libraryID })
          navigate(`/r18?${destination}`, { replace: true })
          return
        }
        if (libraryID && !selected) {
          const next = new URLSearchParams(location.search)
          next.delete('library_id')
          navigate(`/items${next.size ? `?${next}` : ''}`, { replace: true })
          return
        }

        const params = wallQuery(queryKey, selected)
        const shouldShowWall = !isTelevisionView(selected, params) || selected?.Type !== 'tvshows'
        const preservePosition = Boolean(viewTarget) || (state.loadedAt > 0 && state.queryKey === params.toString())
        if (!preservePosition) window.scrollTo(0, 0)
        const restored = wallPrepare(params, preservePosition)
        if (shouldShowWall && !restored) await Promise.all([directoryRead, loadInitialPages()])
        else if (!restored) await directoryRead
        if (!isCurrent()) return
        if (viewTarget) {
          restoreFrame = requestAnimationFrame(() => {
            if (!isCurrent()) return
            if (/^[1-9]\d*$/u.test(viewTarget.focusID)) {
              document.querySelector<HTMLElement>(`.wall-card[data-play="${viewTarget.focusID}"]`)?.focus({ preventScroll: true })
            }
            window.scrollTo(0, viewTarget.scrollY)
          })
        }
        if (restored) {
          await directoryRead
          if (!isCurrent()) return
          if (useReactMediaWallStore.getState().needsRefresh()) void revalidate()
        }
        // 「墙 → 其它页面 → 墙」不经过 popstate，路由的滚动恢复会先把 scrollY 归零一帧；
        // 此时「加载更多」哨兵进入 600px 预取范围，提前拉下一页。等这一帧的滚动落定后再判一次，
        // 让用户自己滚到底时才加载；历史回退（viewTarget 存在）不归零，保持即时加载。
        if (viewTarget) requestAnimationFrame(() => { if (isCurrent()) maybeLoadRef.current() })
        else maybeLoadRef.current()
        setPageReady(true)
      } catch (cause) {
        if (isCurrent()) setPageError(cause instanceof Error ? cause.message : '加载失败')
      }
    }

    async function loadInitialPages() {
      const wanted = Math.max(WALL_PAGE_SIZE, viewTarget?.wallCount || WALL_PAGE_SIZE)
      while (isCurrent()) {
        const state = useReactMediaWallStore.getState()
        if (state.items.length >= wanted || state.done || state.error) break
        if (!await wallLoadMore(current.signal)) break
      }
    }

    async function revalidate() {
      if (!isCurrent()) return
      const refreshed = await wallRefresh(current.signal)
      if (!isCurrent()) return
      if (refreshed && useReactMediaWallStore.getState().dirty) { void revalidate(); return }
      maybeLoadRef.current()
    }

    void enter(directory.signal)
    return () => {
      cancelAnimationFrame(restoreFrame)
      scope.cancel()
      wallCancel()
    }
  }, [history.target, librariesRevision, libraryID, location.search, navigate, queryKey, readLibraries, revision, retryToken, scope, token, wallCancel, wallLoadMore, wallPrepare, wallRefresh])

  const loadMore = useCallback(async (retry = false) => {
    const request = requestRef.current
    const state = useReactMediaWallStore.getState()
    if (!pageReady || !request?.isCurrent() || state.loading || state.done || state.refreshError) return false
    return wallLoadMore(request.signal, retry)
  }, [pageReady, wallLoadMore])

  const maybeLoadRef = useRef<() => void>(() => {})
  const maybeLoad = useCallback(() => {
    const request = requestRef.current
    const state = useReactMediaWallStore.getState()
    if (!pageReady || !request?.isCurrent() || state.loading || state.done || state.error || state.refreshError) return
    if (moreRef.current && moreRef.current.getBoundingClientRect().top <= window.innerHeight + 600) {
      void loadMore().then((loaded) => { if (loaded) requestAnimationFrame(() => maybeLoadRef.current()) })
    }
  }, [loadMore, pageReady])
  maybeLoadRef.current = maybeLoad

  useEffect(() => {
    if (!pageReady) return
    window.addEventListener('scroll', maybeLoad, { passive: true })
    maybeLoad()
    return () => window.removeEventListener('scroll', maybeLoad)
  }, [maybeLoad, pageReady, items.length, loading, done])

  function goFilter(key: string, nextValue: string, toggle = false) {
    const pendingSearch = searchTimer.current !== undefined
    clearTimeout(searchTimer.current)
    searchTimer.current = undefined
    if (key === 'library_id' && libraries.some((item) => String(item.Id) === nextValue && item.SourceType === 'avdb_javdb')) {
      navigate(`/r18?library_id=${encodeURIComponent(nextValue)}`)
      return
    }
    const next = new URLSearchParams(location.search)
    if (pendingSearch) {
      if (search.trim()) next.set('search', search.trim())
      else next.delete('search')
    }
    if (nextValue && !(toggle && query.get(key) === nextValue)) next.set(key, nextValue)
    else next.delete(key)
    next.delete('limit')
    next.delete('offset')
    if (key === 'library_id' || key === 'view') { next.delete('tv_series'); next.delete('tv_season') }
    if (key === 'sort') next.delete('order')
    navigate(`/items${next.size ? `?${next}` : ''}`)
  }

  function updateSearch(nextSearch: string) {
    setSearch(nextSearch)
    clearTimeout(searchTimer.current)
    searchTimer.current = setTimeout(() => {
      searchTimer.current = undefined
      const next = new URLSearchParams(location.search)
      next.delete('tv_series')
      next.delete('tv_season')
      if (nextSearch.trim()) next.set('search', nextSearch.trim())
      else next.delete('search')
      next.delete('limit')
      next.delete('offset')
      navigate(`/items${next.size ? `?${next}` : ''}`, { replace: true })
    }, 400)
  }

  function clearEntity() {
    clearTimeout(searchTimer.current)
    const next = new URLSearchParams(location.search)
    entityParams.forEach(([key]) => next.delete(key))
    navigate(`/items${next.size ? `?${next}` : ''}`)
  }

  function clearFilters() {
    clearTimeout(searchTimer.current)
    const next = new URLSearchParams(location.search)
    for (const key of ['library_id', 'status', 'scrape', 'favorite', 'genre', 'tag', 'studio', 'person', 'collection', 'source_protocol', 'year']) next.delete(key)
    navigate(`/items${next.size ? `?${next}` : ''}`)
  }

  function browseSeries(series: string, season: string) {
    const previousSeries = query.get('tv_series') || ''
    const next = new URLSearchParams(location.search)
    if (series) next.set('tv_series', series)
    else next.delete('tv_series')
    if (season) next.set('tv_season', season)
    else next.delete('tv_season')
    // 进入或退出剧集层级时使用 PUSH 支持浏览器返回到剧集网格；同一剧集内切换季号使用 REPLACE。
    navigate(`/items${next.size ? `?${next}` : ''}`, { replace: Boolean(previousSeries) === Boolean(series) })
  }

  function shuffle() {
    const next = new URLSearchParams(location.search)
    next.set('sort', 'random')
    next.delete('order')
    next.delete('offset')
    navigate(`/items?${next}`)
  }

  const openMovie = useCallback((id: number) => {
    saveViewPosition({ scrollY: Math.max(0, window.scrollY), wallCount: useReactMediaWallStore.getState().items.length, focusID: String(id) })
    document.querySelector<HTMLElement>(`.wall-card[data-play="${id}"]`)?.focus({ preventScroll: true })
    navigate(`/item/${id}${location.search}`)
  }, [location.search, navigate])

  const quickPlay = useCallback((id: number) => {
    const movie = useReactMediaWallStore.getState().items.find((item) => item.id === id)
    if (movie) playerMedia(movie)
  }, [playerMedia])

  async function playRandom() {
    if (randomPlaying || total === 0) return
    randomController.current?.abort()
    const controller = new AbortController()
    randomController.current = controller
    setRandomPlaying(true)
    try {
      const randomQuery = apiQuery(location.search)
      if (!randomQuery.get('status')) randomQuery.set('status', 'success')
      randomQuery.set('sort', 'random')
      randomQuery.set('seed', String((crypto.getRandomValues(new Uint32Array(1))[0]! & 0x7fffffff) || 1))
      randomQuery.set('limit', '1')
      randomQuery.set('offset', '0')
      const result = await catalogApi.items(randomQuery, controller.signal)
      if (controller.signal.aborted) return
      const playableItems = items.filter((entry) => entry.Status === 'success' || entry.Status === 'manual')
      if (result.items[0]) playerMedia(result.items[0])
      else if (playableItems[0]) playerMedia(playableItems[Math.floor(Math.random() * playableItems.length)]!)
      else showToast('未找到可播放的影片', 'error')
    } catch (cause) {
      if (!controller.signal.aborted) showToast(cause instanceof Error ? cause.message : '随机播放失败', 'error')
    } finally {
      if (randomController.current === controller && activeRef.current) setRandomPlaying(false)
    }
  }

  const runCardAction = useCallback(async (kind: 'probe' | 'reread' | 'remove', id: number) => {
    const key = `${kind}:${id}`
    if (busyRef.current.has(key)) return
    if (kind === 'remove' && !window.confirm('确定删除该影片？将删除本地文件（STRM/视频、NFO、图片等）并清理关联网盘源文件。')) return
    const owner = locationRef.current
    busyRef.current = new Set(busyRef.current).add(key)
    setBusy(busyRef.current)
    try {
      if (kind === 'probe') showToast('正在探测…')
      let nextStatus = ''
      if (kind === 'probe') showToast(probeSummary(await mediaApi.probe(id)))
      else if (kind === 'reread') {
        nextStatus = await mediaApi.reread(id)
        showToast(`状态已更新：${statusText[nextStatus] || nextStatus}`)
      } else {
        await mediaApi.remove(id)
        showToast('已删除影片及文件')
      }
      if (activeRef.current && owner === locationRef.current) {
        const request = requestRef.current
        const currentParams = new URLSearchParams(locationRef.current.split('?')[1] || '')
        const statusFilter = currentParams.get('status') || ''
        if (kind === 'remove') {
          wallRemoveItem(id)
          maybeLoadRef.current()
        } else if (kind === 'reread' && statusFilter && nextStatus && statusFilter !== nextStatus) {
          wallRemoveItem(id)
          maybeLoadRef.current()
        } else if (request?.isCurrent() && !currentParams.get('scrape')) {
          try {
            const detail = await catalogApi.detail(String(id), request.signal)
            const nextTags: Record<string, string> = {}
            for (const image of detail.images ?? []) {
              if (image.ImageTag && !nextTags[image.ImageType]) nextTags[image.ImageType] = image.ImageTag
            }
            wallPatchItem(detail.movie, Object.keys(nextTags).length ? nextTags : undefined)
          } catch {
            markDirty()
            await wallRefresh(request.signal)
            maybeLoadRef.current()
          }
        } else {
          markDirty()
          if (request?.isCurrent()) {
            await wallRefresh(request.signal)
            maybeLoadRef.current()
          }
        }
      }
    } catch (cause) {
      showToast(cause instanceof Error ? cause.message : '操作失败', 'error')
    } finally {
      const next = new Set(busyRef.current)
      next.delete(key)
      busyRef.current = next
      setBusy(next)
    }
  }, [markDirty, showToast, wallPatchItem, wallRefresh, wallRemoveItem])

  const mediaType = query.get('media_type') || ''
  const activeStatus = query.get('status') || ''
  const canPlayRandom = total > 0 && !randomPlaying

  return (
    <section className="react-media-wall miyabi-page" aria-label="影视库">
      <header className="miyabi-page-header">
        <div className="miyabi-page-header-copy">
          <h1>{library?.Name || '影视库'}</h1>
          <p className="react-wall-count">
            在此聚合了所有来源的影片 · 共 {total.toLocaleString()} 条{scopeLabel ? ` · ${scopeLabel}` : ''} · 已加载 {items.length.toLocaleString()}
          </p>
        </div>
        <div className="miyabi-page-header-actions">
          <button className="react-detail-action" id="wall-random-play" type="button" disabled={!canPlayRandom}
            title="随机播放当前范围内的影片" onClick={() => void playRandom()}>
            <Shuffle size={14} aria-hidden="true" /><span>{randomPlaying ? '选取中…' : '随机播放'}</span>
          </button>
          {administrator && <button className="react-primary-button" id="probe-media" type="button" disabled={mutationBusy}
            title="探测缺少媒体信息的影片" onClick={() => void probe.run({ only_missing: true })}>
            <Film size={14} aria-hidden="true" /><span>{probe.busy ? '探测中…' : '探测信息'}</span>
          </button>}
        </div>
      </header>

      {pageError && <div className="react-wall-error" role="alert"><p>{pageError}</p><button type="button" onClick={() => setRetryToken((token) => token + 1)}>重试</button></div>}

      {administrator && probe.visible && probe.progress && <div className="react-wall-task" role="status">
        <span>{probe.progress.running ? `探测中 · ${probe.progress.done}/${probe.progress.total} · ${probe.progress.current}`
          : probe.progress.error || `探测完成 · 成功 ${probe.progress.success} · 失败 ${probe.progress.failed}`}</span>
        {probe.busy && <button type="button" disabled={probe.cancelling} onClick={() => void probe.cancel()}>{probe.cancelling ? '正在中止…' : '中止'}</button>}
      </div>}

      <div className="react-wall-controls">
        <div className="react-wall-type-tabs" role="tablist" aria-label="媒体类型">
          <button type="button" role="tab" aria-selected={!mediaType} onClick={() => goFilter('media_type', '')}>
            <Layers3 size={14} aria-hidden="true" /><span>全部</span>{!mediaType && <small>{total.toLocaleString()}</small>}
          </button>
          <button type="button" role="tab" aria-selected={mediaType === 'Movie'} onClick={() => goFilter('media_type', 'Movie')}>
            <Film size={14} aria-hidden="true" /><span>电影</span>{mediaType === 'Movie' && <small>{total.toLocaleString()}</small>}
          </button>
          <button type="button" role="tab" aria-selected={mediaType === 'Episode'} onClick={() => goFilter('media_type', 'Episode')}>
            <Tv size={14} aria-hidden="true" /><span>剧集</span>{mediaType === 'Episode' && <small>{total.toLocaleString()}</small>}
          </button>
        </div>

        <WallFilters query={query} libraries={libraries} search={search} canManage={administrator} cardSize={cardSize}
          onFilter={goFilter} onSearch={updateSearch} onCardSize={setCardSize} onClearEntity={clearEntity}
          onClearAll={clearFilters} onShuffle={shuffle}
          entityAction={entityFavorite ? <FavoriteToggleButton className="wall-entity-favorite" itemId={entityFavorite.Id}
            favorite={entityFavorite.UserData.IsFavorite} label={entityFavorite.Name} onChanged={(favorite) => setEntityFavorite((current) => current
              ? { ...current, UserData: { ...current.UserData, IsFavorite: favorite } } : current)} /> : null} />
      </div>

      {televisionLibrary && !query.get('status') && !activeEntity && !mediaType && <div className="react-tv-view-tabs" role="tablist" aria-label="媒体视图">
        <button type="button" role="tab" aria-selected={browseTelevision} onClick={() => goFilter('view', '')}>
          {library?.Type === 'mixed' ? '影片与电视节目' : '电视节目'}
        </button>
        <button type="button" role="tab" aria-selected={!browseTelevision} onClick={() => goFilter('view', 'index')}>全部媒体索引</button>
      </div>}

      {browseTelevision && library && <TelevisionBrowser key={library.Id} library={library.Id} search={query.get('search') || ''}
        revision={revision} series={query.get('tv_series') || ''} season={query.get('tv_season') || ''}
        onBrowse={browseSeries} onOpen={openMovie} />}
      {browseTelevision && library?.Type === 'mixed' && <h3 className="react-tv-movie-label">影片</h3>}

      {showWall && items.length > 0 && <WallGrid items={items} busy={busy} canManage={administrator}
        onOpen={openMovie} onQuickPlay={quickPlay} onAction={runCardAction} />}

      {showWall && loading && items.length === 0 && <div className="react-wall-grid" aria-label="正在加载影片" aria-busy="true">
        {Array.from({ length: 12 }, (_, index) => <div className="react-wall-skeleton" key={index}>
          <div className="react-wall-skeleton-poster" /><div className="react-wall-skeleton-line" /><div className="react-wall-skeleton-line is-short" />
        </div>)}
      </div>}

      {showWall && pageReady && !pageError && !wallError && total === 0 && <div className="react-wall-empty">
        <Film size={25} aria-hidden="true" /><strong>{emptyTitle}</strong>
        {query.get('search') && <p>试试其它关键词。</p>}
        {administrator && !query.get('search') && <p>开始扫描或手动补录后再来看看。</p>}
      </div>}

      {showWall && wallError && <div className="react-wall-error" role="alert"><p>{wallError}</p><button type="button" onClick={() => void loadMore(true)}>重试加载</button></div>}
      {showWall && refreshError && <div className="react-wall-error" role="alert"><p>列表刷新失败：{refreshError}</p><button type="button" onClick={() => {
        const request = requestRef.current
        if (request?.isCurrent()) void wallRefresh(request.signal)
      }}>重试刷新</button></div>}
      {showWall && refreshing && items.length > 0 && <div className="react-wall-more" aria-live="polite">正在更新列表…</div>}
      {showWall && <div id="wall-more" ref={moreRef} className="react-wall-more" aria-live="polite">
        {loading && items.length > 0 && '正在加载…'}
        {!loading && !done && !wallError && !refreshError && pageReady && <button type="button" onClick={() => void loadMore()}>加载更多</button>}
        {done && total > 0 && items.length > 0 && <span>已显示全部 {items.length.toLocaleString()} 条</span>}
      </div>}
      <span className="react-wall-hidden-state" aria-hidden="true">{activeStatus}</span>
    </section>
  )
}
