import { Activity, Film, Play, RefreshCw, Star, Trash2 } from 'lucide-react'
import { memo, type KeyboardEvent, type MouseEvent } from 'react'
import type { MovieDto, WallUserData } from '../../api/contracts'
import { imageURL } from '../../lib/image-url'
import { numberUnlessInTitle, statusText } from '../../lib/media'
import { useReactPreferencesStore } from '../preferences-store'
import { useImageRetry } from './use-image-retry'
import './media-wall.css'

/**
 * 媒体墙卡片组件属性。
 */
interface Props {
  /** 影片或剧集条目数据（支持列表精简投影或完整 DTO）。 */
  movie: MovieDto
  /** 按图片类型（Primary/Thumb 等）索引的缓存标签映射。 */
  tags?: Record<string, string>
  /** 当前登录用户的播放进度、已看与收藏状态。 */
  userdata?: WallUserData
  /** 正在执行单卡管理操作的键集合（格式如 `probe:12`）。 */
  busy?: Set<string>
  /** 是否展示管理员快捷操作按钮（探测、重读、删除）。 */
  canManage?: boolean
  /** 打开影片详情页的回调，参数为影片 ID。 */
  onOpen: (id: number) => void
  /** 直接启动播放器的回调，参数为影片 ID。 */
  onQuickPlay: (id: number) => void
  /** 触发单卡管理动作的回调，参数为动作类型与影片 ID。 */
  onAction: (kind: 'probe' | 'reread' | 'remove', id: number) => void
}

/**
 * 渲染卡片封面区域：优先使用横版缩略图，其次主海报与远程封面，并在前景图完成懒加载后再挂载模糊垫底背景。
 *
 * @param props 封面所需的影片对象、图片标签与无障碍标题。
 * @param props.movie 影片元数据对象。
 * @param props.tags 图片缓存标签字典。
 * @param props.title 影片显示标题，用于占位态文本与 `aria-label`。
 * @returns 封面图像或占位节点。
 */
function MediaPoster({ movie, tags, title }: { movie: MovieDto; tags?: Record<string, string>; title: string }) {
  const hideImages = useReactPreferencesStore((state) => state.hideImages)
  const primary = movie.PosterPath ? imageURL(movie.id, 'Primary', undefined, tags?.Primary) : ''
  const thumb = movie.LandscapePath ? imageURL(movie.id, 'Thumb', undefined, tags?.Thumb) : ''
  const fallback = movie.cover_url || ''
  const image = useImageRetry(thumb || primary || fallback, fallback, hideImages)

  if (hideImages) {
    return (
      <div className="react-wall-placeholder is-hidden" role="img" aria-label={title}>
        <Film size={24} aria-hidden="true" />
      </div>
    )
  }
  if (!image.current) {
    return (
      <div className="react-wall-placeholder" role="img" aria-label={title}>
        <Film size={24} aria-hidden="true" />
        {(image.retrying || image.failed) && (
          <span>{image.retrying ? '正在重试…' : '图片加载失败'}</span>
        )}
      </div>
    )
  }
  return (
    <>
      {/* 仅在前景 <img loading="lazy"> 进入视口并完成加载后再设置 CSS 背景图，避免屏外百张原图在挂载瞬间并发下载。 */}
      {image.loaded && (
        <div
          className="wall-art-blur"
          aria-hidden="true"
          style={{ backgroundImage: `url("${image.current}")` }}
        />
      )}
      <img
        key={image.revision}
        src={image.current}
        alt=""
        loading="lazy"
        decoding="async"
        onLoad={() => image.onLoad(image.current)}
        onError={() => image.onError(image.current)}
      />
    </>
  )
}

/**
 * 渲染媒体墙或总览货架中的单张影片/剧集卡片。
 *
 * @param props 卡片元数据、用户播放状态及点击/管理回调。
 * @returns 带键盘与无障碍支持的媒体卡片节点。
 */
export const MediaCard = memo(function MediaCard(props: Props) {
  const { movie, tags, userdata, busy = new Set(), canManage = false, onOpen, onQuickPlay, onAction } = props
  const hideImages = useReactPreferencesStore((state) => state.hideImages)
  const title = movie.Title || (canManage ? movie.source_path : `#${movie.id}`)
  const progress = userdata && movie.RuntimeSeconds > 0 && userdata.position_ticks > 0
    ? Math.min(100, Math.round(userdata.position_ticks / (movie.RuntimeSeconds * 10_000_000) * 100)) : 0
  const number = numberUnlessInTitle(movie.Title, movie.Number)
  const codeBadge = movie.Number || number || (movie.television ? `S${movie.television.season}E${movie.television.episode}` : '')
  const playable = ['success', 'manual'].includes(movie.Status)
  const rating = movie.Rating > 0 ? movie.Rating.toFixed(1) : ''
  const subtitleParts = [
    movie.television ? `${movie.television.title} · S${movie.television.season}E${movie.television.episode}` : '',
    movie.Year > 0 ? String(movie.Year) : '',
    movie.source_protocol ? movie.source_protocol.toUpperCase() : '',
  ].filter(Boolean)
  const subtitle = subtitleParts.join(' · ') || 'N/A'
  const additionalPartsCount = movie.additional_parts_count ?? movie.AdditionalParts?.length ?? 0
  const hasBadges = Boolean(codeBadge) || (canManage && movie.Status !== 'success') || userdata?.played || userdata?.favorite || additionalPartsCount > 0

  /**
   * 响应卡片根节点的回车与空格键以打开详情，忽略内部子按钮冒泡上来的按键事件。
   *
   * @param event 键盘按下事件。
   */
  function activate(event: KeyboardEvent<HTMLElement>) {
    if (event.target !== event.currentTarget || (event.key !== 'Enter' && event.key !== ' ')) return
    event.preventDefault()
    onOpen(movie.id)
  }

  /**
   * 包装卡片内部操作按钮点击回调，阻止事件冒泡触发整卡详情跳转。
   *
   * @param action 按钮实际执行的业务动作。
   * @returns 绑定到子按钮 `onClick` 的事件处理器。
   */
  function stopAnd(action: () => void) {
    return (event: MouseEvent<HTMLButtonElement>) => { event.stopPropagation(); action() }
  }

  return (
    <article
      className={`wall-card react-wall-card${hideImages ? ' is-media-hidden' : ''}`}
      data-play={movie.id}
      data-status={movie.Status}
      tabIndex={0}
      aria-label={`查看 ${title} 详情`}
      onClick={() => onOpen(movie.id)}
      onKeyDown={activate}
    >
      <div className="wall-poster react-wall-poster">
        <button
          className="wall-card-hit"
          type="button"
          tabIndex={-1}
          aria-label={`查看 ${title} 详情`}
          onClick={stopAnd(() => onOpen(movie.id))}
        />
        <div className="wall-art">
          <MediaPoster movie={movie} tags={tags} title={title} />
          {!hideImages && <span className="wall-shade" aria-hidden="true" />}
        </div>

        {hasBadges && (
          <div className="wall-badges">
            {codeBadge && <span className="wall-badge code">{codeBadge}</span>}
            {canManage && movie.Status !== 'success' && (
              <span className={`wall-badge ${movie.Status}`}>{statusText[movie.Status] || movie.Status}</span>
            )}
            {userdata?.played && <span className="wall-badge played">已看完</span>}
            {userdata?.favorite && <span className="wall-badge fav" aria-label="已收藏">♥</span>}
            {additionalPartsCount > 0 ? <span className="wall-badge multi">CD×{additionalPartsCount + 1}</span> : null}
          </div>
        )}

        {rating && (
          <div className="wall-rating-pill" aria-hidden="true">
            <Star size={13} fill="currentColor" />
            <span>{rating}</span>
          </div>
        )}

        {playable && (
          <button
            className="wall-play"
            type="button"
            data-quickplay={movie.id}
            title="直接播放"
            aria-label={`播放 ${title}`}
            onClick={stopAnd(() => onQuickPlay(movie.id))}
          >
            <Play size={22} fill="currentColor" />
          </button>
        )}

        {canManage && (
          <div className="wall-actions" aria-label="影片管理操作">
            <button
              className="icon-btn"
              type="button"
              data-probe={movie.id}
              title="探测媒体信息"
              aria-label={`探测 ${title}`}
              disabled={busy.has(`probe:${movie.id}`)}
              onClick={stopAnd(() => onAction('probe', movie.id))}
            >
              <Activity size={14} />
            </button>
            <button
              className="icon-btn"
              type="button"
              data-reread={movie.id}
              title="重读 STRM 与 NFO"
              aria-label={`重读 ${title}`}
              disabled={busy.has(`reread:${movie.id}`)}
              onClick={stopAnd(() => onAction('reread', movie.id))}
            >
              <RefreshCw size={14} />
            </button>
            <button
              className="icon-btn danger"
              type="button"
              data-delete={movie.id}
              title="删除影片及文件"
              aria-label={`删除 ${title}`}
              disabled={busy.has(`remove:${movie.id}`)}
              onClick={stopAnd(() => onAction('remove', movie.id))}
            >
              <Trash2 size={14} />
            </button>
          </div>
        )}

        <div className="wall-cover-caption">
          <strong className="wall-cover-title" title={title}>{title}</strong>
          <p title={subtitle}>{subtitle}</p>
          {progress > 0 && progress < 100 && (
            <div className="wall-progress" aria-label={`已播放 ${progress}%`}>
              <i style={{ width: `${progress}%` }} />
            </div>
          )}
        </div>
      </div>
    </article>
  )
})
