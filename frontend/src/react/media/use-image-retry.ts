import { useEffect, useLayoutEffect, useRef, useState } from 'react'

/**
 * 图片加载与单次重试状态。
 */
interface ImageState {
  /** 当前展示的图片地址；重试等待或彻底失败时为空字符串。 */
  current: string
  /** 当前地址的图片是否已完成解码加载。 */
  loaded: boolean
  /** 所有主地址与回退地址均失败时为 true。 */
  failed: boolean
  /** 待延迟 500ms 重试的图片地址；无待重试项时为空字符串。 */
  retrySource: string
  /** 用于在重试时强制重建 `<img>` 节点的递增版本号。 */
  revision: number
}

/**
 * 管理媒体图片加载、失败回退与单次延迟重试生命周期。
 *
 * @param src 首选图片地址。
 * @param fallback 首选图片失败时的可选回退地址（默认空字符串）。
 * @param disabled 是否禁用图片加载与重试（例如开启隐私隐藏图片模式时）。
 * @returns 当前图片地址、是否已加载完成、失败与重试状态，以及绑定到 `<img>` 的加载和错误回调。
 */
export function useImageRetry(src: string, fallback = '', disabled = false) {
  const [image, setImage] = useState<ImageState>(() => ({
    current: src,
    loaded: false,
    failed: false,
    retrySource: '',
    revision: 0,
  }))
  const current = useRef(image)
  const previousInputs = useRef({ src, fallback })
  const timer = useRef<number | undefined>(undefined)
  const disabledRef = useRef(disabled)
  const triedFallback = useRef(false)
  const triedRetry = useRef(false)
  current.current = image
  disabledRef.current = disabled

  /**
   * 清理尚未触发的延迟重试定时器。
   */
  function clearTimer() {
    if (timer.current !== undefined) window.clearTimeout(timer.current)
    timer.current = undefined
  }

  /**
   * 同步更新引用与 React 状态，避免异步回调读到旧快照。
   *
   * @param next 新的图片状态快照。
   */
  function commit(next: ImageState) {
    current.current = next
    setImage(next)
  }

  useLayoutEffect(() => {
    // 首次挂载且输入未变化时不递增 revision，避免每张卡片同步销毁重建一次 <img>。
    if (previousInputs.current.src === src && previousInputs.current.fallback === fallback) {
      return
    }
    previousInputs.current = { src, fallback }
    clearTimer()
    triedFallback.current = false
    triedRetry.current = false
    commit({
      current: src,
      loaded: false,
      failed: false,
      retrySource: '',
      revision: current.current.revision + 1,
    })
  }, [src, fallback])

  useEffect(() => {
    if (disabled || !image.retrySource) return
    const retrySource = image.retrySource
    if (current.current.retrySource !== retrySource) return
    const id = window.setTimeout(() => {
      timer.current = undefined
      const previous = current.current
      if (disabledRef.current || previous.retrySource !== retrySource) return
      commit({
        ...previous,
        current: retrySource,
        loaded: false,
        retrySource: '',
        failed: false,
        revision: previous.revision + 1,
      })
    }, 500)
    timer.current = id
    return () => {
      window.clearTimeout(id)
      if (timer.current === id) timer.current = undefined
    }
  }, [disabled, image.retrySource])

  useEffect(() => () => clearTimer(), [])

  /**
   * 处理当前活动图片加载成功事件，标记图片已就绪以启用背景模糊层并清除错误状态。
   *
   * @param source 触发 load 事件的图片地址。
   */
  function onLoad(source: string) {
    const previous = current.current
    if (disabledRef.current || previous.current !== source) return
    clearTimer()
    if (!previous.loaded || previous.failed || previous.retrySource) {
      commit({ ...previous, loaded: true, failed: false, retrySource: '' })
    }
  }

  /**
   * 处理当前活动图片加载失败事件：优先切换回退地址，否则安排最多一次 500ms 延迟重试。
   *
   * @param source 触发 error 事件的图片地址。
   */
  function onError(source: string) {
    const previous = current.current
    if (disabledRef.current || !source || previous.current !== source) return
    if (!triedFallback.current && fallback && fallback !== source) {
      triedFallback.current = true
      commit({ ...previous, current: fallback, loaded: false, failed: false, retrySource: '' })
    } else if (fallback === source) {
      // 回退地址已经是当前地址时直接结束，避免永久 404 建立重复重试定时器。
      clearTimer()
      commit({ ...previous, current: '', loaded: false, failed: true, retrySource: '' })
    } else if (!triedRetry.current) {
      triedRetry.current = true
      commit({ ...previous, current: '', loaded: false, failed: false, retrySource: source })
    } else {
      clearTimer()
      commit({ ...previous, current: '', loaded: false, failed: true, retrySource: '' })
    }
  }

  return {
    current: image.current,
    loaded: image.loaded,
    failed: image.failed,
    retrying: Boolean(image.retrySource),
    revision: image.revision,
    onLoad,
    onError,
  }
}
