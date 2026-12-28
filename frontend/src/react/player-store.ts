import { create } from 'zustand'
import type { MovieDto } from '../api/contracts'
import type { R18LocalSource } from '../api/r18'
import { playbackType } from '../lib/playback-type'
import type { PlayerOptions } from '../lib/player'
import type { TrackSelection } from '../lib/player-tracks'

/** Holds the active player and entry points for catalog, local, and trailer playback. */
interface PlayerState {
  /** Currently active player options plus its monotonically increasing dialog ID. */
  current: (PlayerOptions & { id: number }) | null
  /** Opens catalog playback and retains the logical item for watch progress.
   * @param movie Logical movie or episode.
   * @param selection Optional source-specific track choices.
   * @param source Optional selected STRM version and its independent source identity.
   */
  media: (movie: MovieDto, selection?: TrackSelection, source?: { id: number; container: string; media_source_id?: string }) => void
  /** Opens an authenticated local STRM source.
   * @param source Catalog-local source and its file container.
   */
  local: (source: R18LocalSource) => void
  /** Opens an item trailer without movie track or progress association.
   * @param movie Movie that owns the trailer UI title and route.
   * @param url Remote trailer URL used to infer its container.
   */
  trailer: (movie: MovieDto, url: string) => void
  /** Opens the supplied player options and creates a new dialog identity.
   * @param options Player title, URL, format, and optional item/source state.
   */
  open: (options: PlayerOptions) => void
  /** Closes the active player and restores focus to its launch element when possible. */
  close: () => void
}

let nextID = 0
let restoreFocus: HTMLElement | null = null

export const useReactPlayerStore = create<PlayerState>()((set, get) => ({
  current: null,
  /** Opens a movie using the selected STRM while keeping watch progress on its logical item.
   * @param movie Logical movie whose metadata and item ID own the playback session.
   * @param selection Optional audio and subtitle selection for the selected source.
   * @param source Optional movie or television version, including its MediaSourceId.
   */
  media(movie, selection, source) {
    const sourceID = source?.id ?? movie.id
    const mediaSourceId = source?.media_source_id
    const query = mediaSourceId ? `?MediaSourceId=${encodeURIComponent(mediaSourceId)}` : ''
    get().open({
      title: movie.Title || movie.source_path.split(/[\\/]/u).pop() || '播放',
      url: `/Videos/${sourceID}/stream${query}`,
      proxyURL: `/Videos/${sourceID}/proxy${query}`,
      type: playbackType(source?.container || movie.source_container),
      itemId: String(movie.id),
      sourceItemId: String(sourceID),
      mediaSourceId,
      selection,
    })
  },
  local(source) {
    const sourceID = encodeURIComponent(source.item_id)
    get().open({
      title: source.name || '本地 STRM',
      url: `/Videos/${sourceID}/stream`,
      proxyURL: `/Videos/${sourceID}/proxy`,
      type: playbackType(source.container),
      itemId: source.item_id,
      sourceItemId: source.item_id,
    })
  },
  trailer(movie, url) {
    get().open({
      title: `预告片 · ${movie.Title}`,
      url: `/Videos/${encodeURIComponent(String(movie.id))}/trailer`,
      type: playbackType(url),
      itemId: String(movie.id),
      kind: 'trailer',
    })
  },
  open(options) {
    if (!get().current) restoreFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null
    set({ current: { ...options, id: ++nextID } })
  },
  close() {
    const previous = restoreFocus
    set({ current: null })
    restoreFocus = null
    queueMicrotask(() => {
      if (!get().current && previous?.isConnected) previous.focus({ preventScroll: true })
    })
  },
}))

export function activatePlayerRuntime(): () => void {
  return () => useReactPlayerStore.getState().close()
}
