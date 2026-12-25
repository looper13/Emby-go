/**
 * 根据容器格式名称或媒体 URL 推断前端播放器所需的流类型。
 *
 * @param containerOrURL 容器扩展名（如 `mp4`、`mkv`、`m3u8`）或带路径/查询串的视频 URL。
 * @returns 规范化的播放器流类型：`'m3u8'`、`'webm'` 或默认 `'mp4'`。
 */
export function playbackType(containerOrURL: unknown = ''): string {
  const name = typeof containerOrURL === 'string'
    ? containerOrURL.trim().toLowerCase().split(/[?#]/u)[0]?.split('/').pop()
    : ''
  const extension = name?.split('.').pop()
  if (extension === 'm3u8' || extension === 'm3u') return 'm3u8'
  return extension === 'webm' ? 'webm' : 'mp4'
}
