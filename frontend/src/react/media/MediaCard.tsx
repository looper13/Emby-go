import { Activity, Film, Play, RefreshCw, Star, Trash2 } from 'lucide-react'
import type { KeyboardEvent, MouseEvent } from 'react'
import type { MovieDto, WallUserData } from '../../api/contracts'
import { imageURL } from '../../lib/image-url'
import { numberUnlessInTitle, statusText } from '../../lib/media'
import { useReactPreferencesStore } from '../preferences-store'
import { useImageRetry } from './use-image-retry'
import './media-wall.css'

interface Props {
  movie: MovieDto
  tags?: Record<string, string>
  userdata?: WallUserData
  busy?: Set<string>
  canManage?: boolean
  onOpen: (id: number) => void
  onQuickPlay: (id: number) => void
  onAction: (kind: 'probe' | 'reread' | 'remove', id: number) => void
}

function MediaPoster({ movie, tags, title }: { movie: MovieDto; tags?: Record<string, string>; title: string }) {
  const hideImages = useReactPreferencesStore((state) => state.hideImages)
  const cardSize = useReactPreferencesStore((state) => state.cardSize)
  // 按卡片档位取约两倍槽宽，避免紧凑卡片固定下载 480px 图片。
  const imageWidth = cardSize === 'compact' ? 320 : cardSize === 'large' ? 480 : 384
  const primary = movie.PosterPath ? imageURL(movie.id, 'Primary', imageWidth, tags?.Primary) : ''
  const thumb = movie.LandscapePath ? imageURL(movie.id, 'Thumb', imageWidth, tags?.Thumb) : ''
  const fallback = movie.cover_url || ''
  const image = useImageRetry(thumb || primary || fallback, fallback, hideImages)

  if (hideImages) {
    return (
      <div className="react-wall-placeholder is-hidden" role="img" aria-label={title}>
        <Film size={24} aria-hidden="true" />
        <span>{title}</span>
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
      <div
        className="wall-art-blur"
        aria-hidden="true"
        style={{ backgroundImage: `url("${image.current}")` }}
      />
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

/** Renders a movie or episode card using either compact list data or a full movie DTO.
 * @param props Card metadata, user state, and navigation or management callbacks.
 * @returns The accessible media card element.
 */
export function MediaCard(props: Props) {
  const { movie, tags, userdata, busy = new Set(), canManage = false, onOpen, onQuickPlay, onAction } = props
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

  function activate(event: KeyboardEvent<HTMLElement>) {
    if (event.target !== event.currentTarget || (event.key !== 'Enter' && event.key !== ' ')) return
    event.preventDefault()
    onOpen(movie.id)
  }

  function stopAnd(action: () => void) {
    return (event: MouseEvent<HTMLButtonElement>) => { event.stopPropagation(); action() }
  }

  return (
    <article
      className="wall-card react-wall-card"
      data-play={movie.id}
      data-status={movie.Status}
      tabIndex={0}
      role="button"
      aria-label={`查看 ${title} 详情`}
      onClick={() => onOpen(movie.id)}
      onKeyDown={activate}
    >
      <div className="wall-poster react-wall-poster">
        <div className="wall-art">
          <MediaPoster movie={movie} tags={tags} title={title} />
          <span className="wall-shade" aria-hidden="true" />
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
}
