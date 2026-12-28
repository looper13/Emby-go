import type { TrackEngine, TrackSelection } from './player-tracks';
import { bindNativeTracks } from './player-tracks';
import { playbackType } from './playback-type';

export { playbackType };

/**
 * 播放器启动与轨道绑定选项。
 */
export interface PlayerOptions {
  /** 弹窗顶栏展示的媒体标题。 */
  title: string;
  /** 主播放流地址。 */
  url: string;
  /** 播放器流类型（`'mp4'` | `'m3u8'` | `'webm'`）。 */
  type: string;
  /** 直连失败时的可选服务端代理播放地址。 */
  proxyURL?: string;
  /** 关联的 Emby 媒体条目 ID；存在且非预告片时启用选轨与进度回写。 */
  itemId?: string;
  /** 多版本播放时实际媒体源条目 ID。 */
  sourceItemId?: string;
  /** 选中的 Emby MediaSourceId，用于区分同一影片条目下的 STRM 版本。 */
  mediaSourceId?: string;
  /** 播放内容类别：`'trailer'` 表示预告片预览，不读取正片选轨亦不回写正片观看进度。 */
  kind?: 'media' | 'trailer';
  /** 初始续播位置（单位：100ns ticks）。 */
  resumeTicks?: number;
  /** 详情页预先选择的音轨与字幕轨道。 */
  selection?: TrackSelection;
  /** 原生或 HLS 轨道就绪时的回调。 */
  onTracks?: (engine: TrackEngine) => void;
  /** HLS 起始播放秒数。 */
  hlsStartPosition?: number;
  /** 播放器实例挂载完成回调。 */
  onLoaded?: () => void;
  /** 首帧画面渲染完成回调。 */
  onFirstFrame?: () => void;
}
export interface PlayerHandle { url: string; muted: boolean; video?: HTMLVideoElement; on: (name: string, callback: () => void) => void; play: () => Promise<unknown>; destroy: () => void }
export type PlayerFactory = (stage: HTMLElement, options: PlayerOptions) => PlayerHandle;

/**
 * 将 HTMLMediaError 错误码转换为面向用户的中文诊断提示。
 *
 * @param code 浏览器 `HTMLMediaElement.error.code` 错误码（1~4）。
 * @param url 当前尝试加载的媒体地址。
 * @param protocol 当前页面协议（默认 `location.protocol`）。
 * @returns 可读的中文错误说明文本。
 */
function playbackErrorMessage(code: number | undefined, url: string, protocol = location.protocol) {
  if (protocol === 'https:' && /^http:/i.test(url)) return '播放失败：HTTPS 页面无法加载此 HTTP 视频地址，请使用 HTTPS 源';
  if (code === 2) return '视频加载失败，请检查网络或源地址是否失效';
  if (code === 3) return '视频解码失败，浏览器可能不支持该编码';
  if (code === 4) return '视频源不可用或格式不受支持，请检查源地址和浏览器兼容性';
  return '播放失败，请检查网络、源地址或视频格式';
}
export function managePlayer(stage: HTMLElement, options: PlayerOptions, factory: PlayerFactory, report: (message: string) => void) {
  const player = factory(stage, options); let active = true; let usedProxy = false; let reported = false;
  let hasPlayed = false;
  player.on('video:playing', () => { hasPlayed = true; });
  options.onLoaded?.();
  let frame: number | undefined;
  const firstFrame = () => { if (active) options.onFirstFrame?.(); };
  if (options.onFirstFrame && player.video) {
    if (typeof player.video.requestVideoFrameCallback === 'function') frame = player.video.requestVideoFrameCallback(firstFrame);
    else player.video.addEventListener('playing', firstFrame, { once: true });
  }
  player.on('error', () => {
    if (!active) return;
    if (!options.proxyURL || usedProxy) {
      if (!reported) report(playbackErrorMessage(player.video?.error?.code, usedProxy ? options.proxyURL! : options.url));
      reported = true; return;
    }
    usedProxy = true;
    const startingPlayback = !hasPlayed;
    const video = player.video;
    const state = video ? { time: video.currentTime, paused: video.paused, muted: video.muted, volume: video.volume, rate: video.playbackRate } : undefined;
    // Error callbacks run outside the playback gesture. Keep the startup retry eligible for autoplay.
    if (startingPlayback) player.muted = true;
    if (video && state) video.addEventListener('loadedmetadata', () => {
      if (!active) return;
      video.currentTime = state.time; video.volume = state.volume; video.playbackRate = state.rate;
      if (!startingPlayback) video.muted = state.muted;
      if (state.paused && !startingPlayback) video.pause(); else void player.play().catch(() => {});
    }, { once: true });
    player.url = options.proxyURL;
    if (startingPlayback || !state?.paused) try { void player.play().catch(() => {}); } catch { /* Manual playback remains available. */ }
  });
  return { player, destroy() { if (!active) return; active = false; if (frame !== undefined) player.video?.cancelVideoFrameCallback(frame); player.video?.removeEventListener('playing', firstFrame); try { player.destroy(); } catch { /* Dispose the lifetime even if vendor cleanup fails. */ } } };
}
export async function loadPlayerFactory(type = 'mp4'): Promise<PlayerFactory> {
  const module = await import('../vendor/artplayer.min.js');
  const hls = playbackType(type) === 'm3u8' ? await import('./player-hls') : undefined;
  const Constructor = (module.default ?? (window as unknown as { Artplayer: unknown }).Artplayer) as new (options: Record<string, unknown>) => PlayerHandle;
  return (stage, options) => {
    const player = new Constructor({ container: stage, url: options.url, type: options.type, title: options.title,
    customType: hls ? { m3u8: hls.createHlsPlayback(options.onTracks, options.hlsStartPosition) } : {},
    autoplay: true, volume: 1, playbackRate: true, aspectRatio: true, fullscreen: true, fullscreenWeb: true,
    setting: true, hotkey: true, pip: true, theme: '#2b7afe', lang: 'zh-cn' });
    if (!hls && player.video && options.onTracks) player.on('destroy', bindNativeTracks(player.video, options.onTracks));
    return player;
  };
}
