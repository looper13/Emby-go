import { Film } from 'lucide-react'
import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import { ArtworkLightbox } from './ArtworkLightbox'
import './artwork-gallery.css'

interface Props {
  sources: string[]
  originalSources?: string[]
  hidden?: boolean
  label?: string
}

/**
 * 剧照缩略图按钮内容：图片加载失败时退化为清晰占位提示而非破损图标。
 *
 * @param props 缩略图地址与序号。
 * @param props.source 图片 URL。
 * @param props.index 0 基剧照序号。
 * @returns 图像或失败占位节点。
 */
function ArtworkThumbImage({ source, index }: { source: string; index: number }) {
  const [failed, setFailed] = useState(false)
  useEffect(() => setFailed(false), [source])
  if (failed) {
    return (
      <span className="react-detail-image-placeholder" role="img" aria-label={`剧照 ${index + 1} 加载失败`}>
        <Film size={22} aria-hidden="true" />
      </span>
    )
  }
  return (
    <img
      src={source}
      alt={`剧照 ${index + 1}`}
      loading="lazy"
      fetchPriority="low"
      decoding="async"
      onError={() => setFailed(true)}
    />
  )
}

export function ArtworkGallery({ sources, originalSources = sources, hidden = false, label = '剧照' }: Props) {
  const [active, setActive] = useState<number | null>(null)
  const triggers = useRef<Array<HTMLButtonElement | null>>([])
  const originIndex = useRef<number | null>(null)
  const returnFocus = useRef<HTMLButtonElement | null>(null)
  const sourceKey = originalSources.join('\u0000')

  useLayoutEffect(() => {
    setActive(null)
    originIndex.current = null
    returnFocus.current = null
  }, [hidden, sourceKey])

  useEffect(() => {
    if (active !== null || !returnFocus.current) return
    const trigger = returnFocus.current
    returnFocus.current = null
    if (trigger.isConnected) trigger.focus({ preventScroll: true })
  }, [active])

  function close() {
    returnFocus.current = originIndex.current === null ? null : triggers.current[originIndex.current] ?? null
    originIndex.current = null
    setActive(null)
  }

  if (hidden || sources.length === 0) return null
  return <>
    <section className="detail-section react-artwork-gallery" aria-label="影片剧照">
      <h3>{label} <small>{sources.length}</small></h3>
      <div className="react-detail-artwork-grid">
        {sources.map((source, index) => <button key={`${index}:${source}`} ref={element => { triggers.current[index] = element }}
          type="button" className="react-detail-artwork-thumb" title={`查看剧照 ${index + 1}`} aria-label={`查看剧照 ${index + 1}`}
          onClick={() => { originIndex.current = index; setActive(index) }}>
          <ArtworkThumbImage source={source} index={index} />
        </button>)}
      </div>
    </section>
    {active !== null && <ArtworkLightbox sources={originalSources} index={active} onChange={setActive} onClose={close} />}
  </>
}
