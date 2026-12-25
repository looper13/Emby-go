import { Film, Heart, List, RefreshCw, Search } from 'lucide-react'
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { Link, useLocation, useNavigate } from 'react-router-dom'
import { favoritesApi, favoriteDestination, type FavoriteItem } from '../../api/favorites'
import { javdbCommunityApi, javdbListFavoriteDestination, type JavdbListFavorite } from '../../api/javdb-community'
import { imageURL } from '../../lib/image-url'
import { useAppRuntimeStore } from '../app-store'
import { useReactAuthStore } from '../auth-store'
import { usePageRequest } from '../hooks/use-page-request'
import { useReactPreferencesStore, type CardSize } from '../preferences-store'
import { PageState } from './PageState'
import './basic-pages.css'

/** 收藏页顶部可切换的实体类别标签列表。 */
const favoriteTabs = [
  ['Movie,Episode', '影片与单集'],
  ['Series,Season', '剧集与季'],
  ['Person', '演员'],
  ['Genre', '类型'],
  ['Studio', '厂商'],
  ['Tag', '标签'],
  ['BoxSet', '合集'],
  ['JavDB', 'AVdb 清单'],
] as const

/** Emby 实体类型到中文显示标签的映射字典。 */
const favoriteTypeLabels: Record<string, string> = {
  Movie: '电影',
  Episode: '单集',
  Series: '剧集',
  Season: '季',
  Person: '演员',
  Genre: '类型',
  Studio: '厂商',
  Tag: '标签',
  BoxSet: '合集',
}

/**
 * 收藏浏览页：支持按媒体/演员/类型/AVdb 清单分类查看、搜索、调整卡片密度及一键取消收藏。
 *
 * @returns 收藏页视图组件。
 */
export function FavoritesPage() {
  const location = useLocation()
  const navigate = useNavigate()
  const toast = useAppRuntimeStore((state) => state.showToast)
  const hideImages = useReactPreferencesStore((state) => state.hideImages)
  const cardSize = useReactPreferencesStore((state) => state.cardSize)
  const setCardSize = useReactPreferencesStore((state) => state.setCardSize)
  const token = useReactAuthStore((state) => state.token)
  const scope = usePageRequest()
  const query = useMemo(() => new URLSearchParams(location.search), [location.search])
  const type = favoriteTabs.some(([id]) => id === query.get('type')) ? query.get('type')! : favoriteTabs[0]![0]
  const offsetRaw = Number(query.get('offset') || 0)
  const offset = Number.isSafeInteger(offsetRaw) && offsetRaw >= 0 ? offsetRaw : 0
  const isList = type === 'JavDB'
  const [search, setSearch] = useState(query.get('search') || '')
  const [items, setItems] = useState<FavoriteItem[]>([])
  const [listItems, setListItems] = useState<JavdbListFavorite[]>([])
  const [total, setTotal] = useState(0)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [busy, setBusy] = useState<string>()
  const previousToken = useRef(token)
  const limit = 48

  useEffect(() => {
    if (previousToken.current === token) return
    previousToken.current = token
    setItems([])
    setListItems([])
    setTotal(0)
  }, [token])

  const load = useCallback(async () => {
    const request = scope.begin()
    const requestToken = token
    const isCurrent = () => request.isCurrent() && useReactAuthStore.getState().token === requestToken
    setLoading(true)
    setError('')
    setSearch(query.get('search') || '')
    try {
      const result = isList
        ? await javdbCommunityApi.listFavorites(query.get('search') || '', offset, request.signal)
        : await favoritesApi.list(type, query.get('search') || '', offset, request.signal)
      if (!isCurrent()) return
      if (offset > 0 && result.items.length === 0 && result.total > 0) {
        const last = Math.max(0, Math.ceil(result.total / limit) - 1) * limit
        const next = new URLSearchParams(location.search)
        if (last) next.set('offset', String(last))
        else next.delete('offset')
        navigate(`/favorites${next.size ? `?${next}` : ''}`, { replace: true })
        return
      }
      if (isList) {
        setListItems(result.items as JavdbListFavorite[])
        setItems([])
      } else {
        setItems(result.items as FavoriteItem[])
        setListItems([])
      }
      setTotal(result.total)
    } catch (cause) {
      if (isCurrent()) setError(cause instanceof Error ? cause.message : '无法读取收藏')
    } finally {
      if (isCurrent()) setLoading(false)
    }
  }, [isList, location.search, navigate, offset, query, scope, token, type])

  useEffect(() => { void load() }, [load])

  /**
   * 更新收藏页 URL 查询参数并推入路由历史。
   *
   * @param patch 需要修改或清除（传 `undefined` 或空串）的查询参数映射。
   */
  function updateQuery(patch: Record<string, string | undefined>) {
    const next = new URLSearchParams(location.search)
    for (const [key, value] of Object.entries(patch)) {
      if (value) next.set(key, value)
      else next.delete(key)
    }
    navigate(`/favorites${next.size ? `?${next}` : ''}`)
  }

  /**
   * 取消收藏单个媒体条目或 AVdb 清单并刷新列表。
   *
   * @param item 待取消收藏的媒体条目或清单引用对象。
   * @param key 防重复点击的唯一忙碌键。
   * @param name 用于 Toast 反馈的条目名称。
   */
  async function removeItem(item: FavoriteItem | JavdbListFavorite, key: string, name: string) {
    if (busy) return
    setBusy(key)
    try {
      if ('list_id' in item) await javdbCommunityApi.removeListFavorite(item.library_id, item.list_id)
      else await favoritesApi.set(item.Id, false)
      toast(`已取消收藏「${name}」`)
      await load()
    } catch (cause) {
      toast(cause instanceof Error ? cause.message : '取消收藏失败', 'error')
    } finally {
      setBusy(undefined)
    }
  }

  return (
    <div className="miyabi-page">
      <header className="miyabi-page-header">
        <div className="miyabi-page-header-copy">
          <h1>收藏</h1>
          <p>已收藏的影片、剧集、演员与 AVdb 清单</p>
        </div>
      </header>
      <nav className="react-favorites-tabs" role="tablist" aria-label="收藏类型">
        {favoriteTabs.map(([id, label]) => (
          <button key={id} type="button" role="tab" aria-selected={type === id} onClick={() => updateQuery({ type: id, offset: undefined })}>
            {label}
          </button>
        ))}
      </nav>
      <form className="react-page-toolbar" onSubmit={(event) => { event.preventDefault(); updateQuery({ search: search.trim(), offset: undefined }) }}>
        <label className="react-page-field" style={{ flex: '1 1 220px', maxWidth: 380 }}>
          搜索收藏
          <input aria-label="搜索收藏" type="search" value={search} onChange={(event) => setSearch(event.currentTarget.value)} placeholder="搜索收藏" />
        </label>
        <div className="react-page-actions">
          <button className="react-icon-button" type="submit" title="搜索" aria-label="搜索"><Search size={16} /></button>
          <button className="react-icon-button" type="button" title="刷新收藏" aria-label="刷新收藏" disabled={loading} onClick={() => void load()}><RefreshCw size={16} /></button>
          <fieldset className="react-card-sizes" aria-label="卡片尺寸">
            <legend>卡片尺寸</legend>
            {(['compact', 'normal', 'large'] as CardSize[]).map((size) => (
              <button
                key={size}
                type="button"
                aria-pressed={cardSize === size}
                title={`${size === 'compact' ? '紧凑' : size === 'normal' ? '标准' : '舒适大图'}卡片`}
                onClick={() => setCardSize(size)}
              >
                {size === 'compact' ? 'S' : size === 'normal' ? 'M' : 'L'}
              </button>
            ))}
          </fieldset>
        </div>
        <span className="react-page-muted">{total} 项收藏</span>
      </form>
      <PageState loading={loading && !items.length && !listItems.length} error={error} empty={false} retry={() => void load()} label="收藏" />
      {isList && listItems.length > 0 && (
        <div className="react-favorites-grid">
          {listItems.map((item) => {
            const destination = javdbListFavoriteDestination(item)
            return (
              <article className="react-favorite-card" key={`${item.library_id}:${item.list_id}`}>
                <Link to={{ pathname: destination.path, search: new URLSearchParams(destination.query).toString() }}>
                  <div className="react-favorite-art"><List size={33} aria-hidden="true" /></div>
                  <div className="react-favorite-copy">
                    <strong title={item.name}>{item.name}</strong>
                    <small>AVdb 清单{item.movie_count !== undefined ? ` · ${item.movie_count} 部` : ''}</small>
                  </div>
                </Link>
                <button
                  className="react-favorite-remove"
                  type="button"
                  title={`取消收藏清单 · ${item.name}`}
                  aria-label={`取消收藏清单 · ${item.name}`}
                  disabled={busy === `list:${item.library_id}:${item.list_id}`}
                  onClick={() => void removeItem(item, `list:${item.library_id}:${item.list_id}`, item.name)}
                >
                  <Heart size={15} fill="currentColor" />
                </button>
              </article>
            )
          })}
        </div>
      )}
      {!isList && items.length > 0 && (
        <div className="react-favorites-grid">
          {items.map((item) => {
            const destination = favoriteDestination(item)
            const to = destination.query ? { pathname: destination.path, search: new URLSearchParams(destination.query).toString() } : destination.path
            return (
              <article className="react-favorite-card" key={item.Id}>
                <Link to={to}>
                  <div className="react-favorite-art">
                    {!hideImages && item.ImageTags.Primary
                      ? <img src={imageURL(item.Id, 'Primary', undefined, item.ImageTags.Primary)} alt={item.Name} loading="lazy" />
                      : <Film size={33} aria-hidden="true" />}
                  </div>
                  <div className="react-favorite-copy">
                    <strong title={item.Name}>{item.Name}</strong>
                    <small>{favoriteTypeLabels[item.Type] || item.Type}</small>
                  </div>
                </Link>
                <button
                  className="react-favorite-remove"
                  type="button"
                  title={`取消收藏 · ${item.Name}`}
                  aria-label={`取消收藏 · ${item.Name}`}
                  disabled={busy === `item:${item.Id}`}
                  onClick={() => void removeItem(item, `item:${item.Id}`, item.Name)}
                >
                  <Heart size={15} fill="currentColor" />
                </button>
              </article>
            )
          })}
        </div>
      )}
      {!loading && !error && !(isList ? listItems.length : items.length) && (
        <div className="react-empty-panel">
          <Heart size={26} aria-hidden="true" />
          <strong>{search ? '没有匹配的收藏' : '暂无收藏'}</strong>
          <p>{search ? '换个关键词试试，或清空搜索查看全部收藏。' : '在影片或演员上点击心形按钮，就会出现在这里。'}</p>
        </div>
      )}
      {(total > limit || offset > 0) && (
        <nav className="react-page-pager" aria-label="收藏分页">
          <button className="react-icon-button" type="button" title="上一页" aria-label="上一页" disabled={loading || offset === 0} onClick={() => updateQuery({ offset: offset > limit ? String(offset - limit) : undefined })}>‹</button>
          <span>{Math.floor(offset / limit) + 1} / {Math.max(1, Math.ceil(total / limit))}</span>
          <button className="react-icon-button" type="button" title="下一页" aria-label="下一页" disabled={loading || offset + limit >= total} onClick={() => updateQuery({ offset: String(offset + limit) })}>›</button>
        </nav>
      )}
    </div>
  )
}
