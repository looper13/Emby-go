import { useCallback, useEffect, useRef } from 'react'
import { useBeforeUnload as useRouterBeforeUnload, useBlocker } from 'react-router-dom'

/**
 * 在路由离开前拦截未保存表单，提示管理员确认放弃草稿；当 `busy` 为真时静默阻止离开。
 *
 * @param when 表单是否存在未保存更改。
 * @param message 浏览器确认提示文本。
 * @param busy 表单是否正在提交写入。
 * @returns 用于在代码显式导航前临时放行下一次跳转的开关函数。
 */
export function useConfirmLeave(when: boolean, message: string, busy = false) {
  const allowNextRef = useRef(false)
  const blocker = useBlocker(({ currentLocation, nextLocation }) =>
    !allowNextRef.current && (when || busy) && currentLocation.pathname !== nextLocation.pathname)

  useEffect(() => {
    if (blocker.state !== 'blocked') return
    if (busy) {
      blocker.reset()
      return
    }
    if (window.confirm(message)) blocker.proceed()
    else blocker.reset()
  }, [blocker, busy, message])

  return useCallback((allow: boolean) => { allowNextRef.current = allow }, [])
}

/**
 * 在浏览器关闭或刷新标签页前，若表单存在未保存修改则触发原生 `beforeunload` 提示。
 *
 * @param when 是否启用关闭前提示。
 */
export function useBeforeUnload(when: boolean) {
  useRouterBeforeUnload(useCallback((event) => {
    if (!when) return
    event.preventDefault()
    event.returnValue = ''
  }, [when]))
}
