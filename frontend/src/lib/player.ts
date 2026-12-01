import type { TrackEngine, TrackSelection } from './player-tracks';
import { bindNativeTracks } from './player-tracks';
export interface PlayerOptions { title: string; url: string; type: string; proxyURL?: string; itemId?: string; sourceItemId?: string; resumeTicks?: number; selection?: TrackSelection; onTracks?: (engine: TrackEngine) => void; hlsStartPosition?: number; onLoaded?: () => void; onFirstFrame?: () => void }
export interface PlayerHandle { url: string; muted: boolean; video?: HTMLVideoElement; on: (name: string, callback: () => void) => void; play: () => Promise<unknown>; destroy: () => void }
export type PlayerFactory = (stage: HTMLElement, options: PlayerOptions) => PlayerHandle;
export function playbackType(containerOrURL: unknown = '') {
  const name = typeof containerOrURL === 'string' ? containerOrURL.trim().toLowerCase().split(/[?#]/u)[0]?.split('/').pop() : '';
  const extension = name?.split('.').pop();
  if (extension === 'm3u8' || extension === 'm3u') return 'm3u8';
  return extension === 'webm' ? 'webm' : 'mp4';
}
export function playbackErrorMessage(code: number | undefined, url: string, protocol = location.protocol) {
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
