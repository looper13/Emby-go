import { apiClient } from './client';
import { parseDetail, parseItemsTotal, parseLibraries, parseStatus, parseWall } from './contracts';
import type { MovieDto, WallUserData } from './contracts';

export interface ResumeEntry {
  movie: MovieDto;
  tags?: Record<string, string>;
  userdata?: WallUserData;
}

interface EmbyResumeItem {
  Id: string | number;
  Name?: string;
  OriginalTitle?: string;
  IndexNumber?: number;
  ParentIndexNumber?: number;
  SeriesName?: string;
  Overview?: string;
  ProductionYear?: number;
  CommunityRating?: number;
  RunTimeTicks?: number;
  ImageTags?: Record<string, string>;
  UserData?: {
    Played?: boolean;
    IsFavorite?: boolean;
    PlaybackPositionTicks?: number;
  };
}

export const catalogApi = {
  /** Loads a card-oriented page from the admin catalog API.
   * @param query Filtering, sorting, and paging values for the request.
   * @param signal Optional cancellation signal for route-scoped reads.
   * @returns A validated wall page with compact movie fields.
   */
  async items(query: URLSearchParams, signal?: AbortSignal) {
    const wallQuery = new URLSearchParams(query);
    wallQuery.set('fields', 'wall');
    return parseWall(await apiClient.request(`/api/admin/items?${wallQuery}`, { auth: 'required', signal }));
  },
  async detail(id: string, signal?: AbortSignal) {
    return parseDetail(await apiClient.request(`/api/admin/items/${encodeURIComponent(id)}/detail`, { auth: 'required', signal }));
  },
  async libraries(signal?: AbortSignal) {
    return parseLibraries(await apiClient.request('/api/browse/libraries', { auth: 'required', signal }));
  },
  async status(signal?: AbortSignal) {
    return parseStatus(await apiClient.request('/api/admin/status', { auth: 'required', signal }));
  },
  /** Reads the count of playable movies without loading their complete metadata.
   * @param signal Optional cancellation signal for route-scoped reads.
   * @returns The number of matching movies.
   */
  async successTotal(signal?: AbortSignal) {
    return parseItemsTotal(await apiClient.request('/api/admin/items?status=success&limit=1&fields=wall', {
      auth: 'required', signal,
    }));
  },
  async resume(userId: string | number = 1, signal?: AbortSignal): Promise<ResumeEntry[]> {
    try {
      const raw = (await apiClient.request(`/Users/${encodeURIComponent(String(userId))}/Items/Resume?Limit=12`, { auth: 'required', signal })) as { Items?: EmbyResumeItem[] } | null | undefined;
      const list = Array.isArray(raw?.Items) ? raw.Items : [];
      return list.map((item: EmbyResumeItem) => ({
        movie: {
          id: Number(item.Id),
          library_id: 1,
          source_path: '',
          Status: 'success',
          Title: item.Name || '',
          OriginalTitle: item.OriginalTitle || '',
          Number: item.IndexNumber != null ? String(item.IndexNumber) : '',
          Plot: item.Overview || '',
          PosterPath: item.ImageTags?.Primary ? 'poster' : '',
          LandscapePath: item.ImageTags?.Thumb || item.ImageTags?.Backdrop ? 'thumb' : '',
          BackdropPath: '',
          cover_url: '',
          Year: item.ProductionYear || 0,
          Rating: item.CommunityRating || 0,
          RuntimeSeconds: item.RunTimeTicks ? Math.round(item.RunTimeTicks / 10000000) : 0,
          television: item.SeriesName ? {
            series_path: '',
            title: item.SeriesName,
            original_title: '',
            plot: '',
            year: 0,
            season: item.ParentIndexNumber || 1,
            episode: item.IndexNumber || 1,
          } : undefined,
        } as MovieDto,
        tags: (item.ImageTags || {}) as Record<string, string>,
        userdata: {
          played: item.UserData?.Played ?? false,
          favorite: item.UserData?.IsFavorite ?? false,
          position_ticks: item.UserData?.PlaybackPositionTicks ?? 0,
        } as WallUserData,
      }));
    } catch {
      return [];
    }
  },
  async latest(signal?: AbortSignal) {
    try {
      return await catalogApi.items(new URLSearchParams({ status: 'success', sort: 'datecreated', order: 'desc', limit: '12' }), signal);
    } catch {
      return { items: [], total: 0, image_tags: {} };
    }
  },
};
