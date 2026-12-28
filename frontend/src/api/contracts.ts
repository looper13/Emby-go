// These are consumed fields of the raw DTOs, not a global key-renaming layer.
export interface Credentials {
  Username: string;
  Pw: string;
}

export interface AuthStatusDto { initialized: boolean }

export interface UserDto {
  Id: string;
  Name: string;
  ServerId: string;
  ServerName: string;
  Policy: { IsAdministrator: boolean };
}

export interface LoginDto {
  AccessToken: string;
  ServerId: string;
  User: UserDto;
}

export type LibraryContentType = 'movies' | 'tvshows' | 'mixed';
export interface LibraryDto { Id: number; Name: string; Path: string; Paths?: string[]; ProxyHeaders?: Record<string, string>; SourceType?: 'nfo_directory' | 'avdb_javdb'; Enabled?: boolean; ProxyEnabled?: boolean; ResolveRedirects?: boolean; AutoScrapeNew?: boolean; Revision?: number; Type?: LibraryContentType | '' }
export interface LibrariesDto { items: LibraryDto[] | null; total: number }

export function libraryDirectoryPaths(library: LibraryDto): string[] {
  return library.Paths?.length ? [...library.Paths] : library.Path ? [library.Path] : [];
}
export interface StatusDto { success: number; manual: number; pending: number; incompatible: number }

export interface MovieDto {
  id: number; library_id: number; source_path: string; Status: string;
  Title: string; OriginalTitle: string; Number: string; Plot: string;
  Year: number; Rating: number; RuntimeSeconds: number;
  PosterPath: string; LandscapePath: string; BackdropPath: string; cover_url: string;
  source_protocol?: string; source_container?: string; trailer_url?: string; collection?: string;
  Genres?: string[] | null; Tags?: string[] | null; Studios?: string[] | null; AdditionalParts?: string[] | null;
  /** Number of extra segments when the wall response omits AdditionalParts paths. */
  additional_parts_count?: number;
  Maker?: string; Label?: string; Director?: string; official_rating?: string; NFOPath?: string;
  created_at?: string; last_scrape_at?: string; last_scrape_error?: string;
  television?: { series_path: string; title: string; original_title: string; plot: string; year: number; season: number; episode: number };
}
export interface WallUserData { position_ticks: number; played: boolean; favorite: boolean }
export interface WallDto {
  items: MovieDto[]; total: number;
  image_tags: Record<string, Record<string, string>>;
  userdata?: Record<string, WallUserData>;
}
export interface ImageDto { ImageType: string; ImageTag?: string; ImageIndex?: number }
export interface ActorDto { name: string; has_image: boolean; image_tag?: string; favorite?: boolean }
export interface StreamDto { Index?: number; Type?: string; Codec?: string; Width?: number; Height?: number; BitRate?: number; Profile?: string; BitDepth?: number; ChannelLayout?: string; Channels?: number; Language?: string; SampleRate?: number; IsDefault?: boolean; IsForced?: boolean; IsExternal?: boolean }
export interface FileDto { index: number; role: string; name: string; path: string; size: number; probed: boolean; streams: StreamDto[] }
export interface SimilarDto { Id: string; Name: string; ImageTags?: Record<string, string>; ProductionYear?: number; RunTimeTicks?: number; CommunityRating?: number }
/** A selectable STRM source. Older television responses identify it solely by id. */
export interface EpisodeVersionDto { id: number; media_source_id?: string; name: string; container: string; playable: boolean }
export interface DetailDto { movie: MovieDto; library_name: string; playable: boolean; favorite?: boolean; images?: ImageDto[]; actors?: ActorDto[]; files?: FileDto[]; versions?: EpisodeVersionDto[]; modified_at?: string }

/** Parses the complete movie DTO used by detail and legacy list responses.
 * @param value Raw JSON value from the service.
 * @returns A validated movie DTO.
 */
export function parseMovie(value: unknown): MovieDto {
  if (!isRecord(value) || !isCount(value.id) || value.id === 0 || !isCount(value.library_id)
    || typeof value.Title !== 'string' || typeof value.Status !== 'string'
    || typeof value.source_path !== 'string') return invalidDto();
  const strings = ['OriginalTitle', 'Number', 'Plot', 'PosterPath', 'LandscapePath', 'BackdropPath', 'cover_url'] as const;
  const numbers = ['Year', 'Rating', 'RuntimeSeconds'] as const;
  for (const key of strings) if (typeof value[key] !== 'string') return invalidDto();
  for (const key of numbers) if (typeof value[key] !== 'number' || !Number.isFinite(value[key])) return invalidDto();
  const movie = Object.fromEntries(['id', 'library_id', 'source_path', 'Status', 'Title', ...strings, ...numbers]
    .map(key => [key, value[key]])) as unknown as MovieDto;
  for (const key of ['source_protocol', 'source_container', 'trailer_url', 'collection', 'Maker', 'Label', 'Director', 'official_rating', 'NFOPath', 'created_at', 'last_scrape_at', 'last_scrape_error'] as const) {
    if (value[key] != null && typeof value[key] !== 'string') return invalidDto(); movie[key] = (value[key] ?? '') as string;
  }
  for (const key of ['Genres', 'Tags', 'Studios', 'AdditionalParts'] as const) {
    const values = array(value[key]); if (values.some(v => typeof v !== 'string')) return invalidDto(); movie[key] = values as string[];
  }
  if (value.television != null) {
    const tv = obj(value.television);
    for (const key of ['series_path', 'title', 'original_title', 'plot'] as const) {
      if (typeof tv[key] !== 'string') return invalidDto();
    }
  }
  const television = parseTelevision(value.television);
  if (television) movie.television = television;
  if (value.additional_parts_count != null) {
    if (!isCount(value.additional_parts_count)) return invalidDto();
    movie.additional_parts_count = value.additional_parts_count;
  }
  return movie;
}

/** Parses the smaller movie DTO returned for card-oriented list requests.
 * @param value Raw JSON value from the service.
 * @returns A validated movie DTO with omitted detail fields set to empty defaults.
 */
function parseWallMovie(value: unknown): MovieDto {
  if (!isRecord(value) || !isCount(value.id) || value.id === 0 || !isCount(value.library_id)
    || typeof value.Title !== 'string' || typeof value.Status !== 'string'
    || typeof value.source_path !== 'string') return invalidDto();

  const movie: MovieDto = {
    id: value.id,
    library_id: value.library_id,
    source_path: value.source_path,
    Status: value.Status,
    Title: value.Title,
    OriginalTitle: wallString(value, 'OriginalTitle'),
    Number: wallString(value, 'Number'),
    Plot: wallString(value, 'Plot'),
    Year: wallNumber(value, 'Year'),
    Rating: wallNumber(value, 'Rating'),
    RuntimeSeconds: wallNumber(value, 'RuntimeSeconds'),
    PosterPath: wallString(value, 'PosterPath'),
    LandscapePath: wallString(value, 'LandscapePath'),
    BackdropPath: wallString(value, 'BackdropPath'),
    cover_url: wallString(value, 'cover_url'),
  };
  for (const key of ['source_protocol', 'source_container', 'trailer_url', 'collection', 'Maker', 'Label', 'Director', 'official_rating', 'NFOPath', 'created_at', 'last_scrape_at', 'last_scrape_error'] as const) {
    if (value[key] != null && typeof value[key] !== 'string') return invalidDto();
    movie[key] = wallString(value, key);
  }
  for (const key of ['Genres', 'Tags', 'Studios', 'AdditionalParts'] as const) {
    const values = array(value[key]);
    if (values.some(item => typeof item !== 'string')) return invalidDto();
    movie[key] = values as string[];
  }
  const television = parseTelevision(value.television);
  if (television) movie.television = television;
  if (value.additional_parts_count != null) {
    if (!isCount(value.additional_parts_count)) return invalidDto();
    movie.additional_parts_count = value.additional_parts_count;
  } else {
    movie.additional_parts_count = movie.AdditionalParts?.length ?? 0;
  }
  return movie;
}

/** Parses television metadata shared by full movie and compact wall responses.
 * @param value Raw television metadata or null when the movie is not an episode.
 * @returns Validated television metadata, or undefined when not present.
 */
function parseTelevision(value: unknown): MovieDto['television'] {
  if (value == null) return undefined;
  const tv = obj(value);
  if (!isCount(tv.season) || !isCount(tv.episode) || tv.episode < 1 || !isCount(tv.year)) return invalidDto();
  return {
    series_path: wallString(tv, 'series_path'),
    title: str(tv.title),
    original_title: wallString(tv, 'original_title'),
    plot: wallString(tv, 'plot'),
    year: tv.year,
    season: tv.season,
    episode: tv.episode,
  };
}

/** Reads an optional string with an empty-string default and validates present values.
 * @param value Object containing the selected property.
 * @param key Property name to read.
 * @returns The property string or an empty string when omitted.
 */
function wallString(value: Record<string, unknown>, key: string): string {
  return value[key] == null ? '' : str(value[key]);
}

/** Reads an optional finite number with a zero default and validates present values.
 * @param value Object containing the selected property.
 * @param key Property name to read.
 * @returns The property number or zero when omitted.
 */
function wallNumber(value: Record<string, unknown>, key: string): number {
  const number = value[key];
  if (number == null) return 0;
  return typeof number === 'number' && Number.isFinite(number) ? number : invalidDto();
}

/** Parses list envelope fields and accepts both full and compact movie objects.
 * @param value Raw list response from the service.
 * @returns A validated wall response.
 */
export function parseWall(value: unknown): WallDto {
  if (!isRecord(value) || !isCount(value.total) || (value.items !== null && !Array.isArray(value.items))) return invalidDto();
  const image_tags: WallDto['image_tags'] = {};
  if (value.image_tags != null) {
    if (!isRecord(value.image_tags)) return invalidDto();
    for (const [id, tags] of Object.entries(value.image_tags)) {
      if (!/^[1-9]\d*$/u.test(id) || !isRecord(tags) || Object.values(tags).some(tag => typeof tag !== 'string')) return invalidDto();
      image_tags[id] = tags as Record<string, string>;
    }
  }
  const userdata: Record<string, WallUserData> = {};
  if (value.userdata != null) {
    if (!isRecord(value.userdata)) return invalidDto();
    for (const [id, ud] of Object.entries(value.userdata)) {
      if (!/^[1-9]\d*$/u.test(id) || !isRecord(ud) || !isCount(ud.position_ticks) || typeof ud.played !== 'boolean' || typeof ud.favorite !== 'boolean') return invalidDto();
      userdata[id] = { position_ticks: ud.position_ticks, played: ud.played, favorite: ud.favorite };
    }
  }
  return { items: (value.items ?? []).map(parseWallMovie), total: value.total, image_tags, userdata };
}

/** Validates detail metadata and keeps the optional source identity for version selection.
 * @param value Raw detail response from the service.
 * @returns The validated detail page DTO, or throws for malformed fields.
 */
export function parseDetail(value: unknown): DetailDto {
  if (!isRecord(value) || typeof value.library_name !== 'string' || typeof value.playable !== 'boolean') return invalidDto();
  const favorite = value.userdata == null ? false : obj(value.userdata).IsFavorite;
  if (typeof favorite !== 'boolean') return invalidDto();
  return { movie: parseMovie(value.movie), library_name: value.library_name, playable: value.playable,
    favorite,
    images: array(value.images).map(v => { const r = obj(v); return { ImageType: str(r.ImageType), ImageTag: optionalString(r.ImageTag), ImageIndex: optionalNumber(r.ImageIndex) }; }),
    actors: array(value.actors).map(v => { const r = obj(v); if (typeof r.has_image !== 'boolean' || (r.favorite != null && typeof r.favorite !== 'boolean')) return invalidDto(); return { name: str(r.name), has_image: r.has_image, image_tag: optionalString(r.image_tag), favorite: r.favorite === true }; }),
    files: array(value.files).map(v => { const r = obj(v); if (!isCount(r.index) || !isCount(r.size) || typeof r.probed !== 'boolean') return invalidDto();
      return { index: r.index, size: r.size, probed: r.probed, name: str(r.name), path: str(r.path), role: str(r.role), streams: array(r.streams).map(parseStream) }; }),
    versions: array(value.versions).map(
      /** Parses one playback version while accepting legacy numeric-only television identities.
       * @param v Raw version object.
       * @returns A validated source choice.
       */
      v => {
        const r = obj(v);
        if (!isCount(r.id) || r.id === 0 || typeof r.playable !== 'boolean') return invalidDto();
        return { id: r.id, media_source_id: optionalString(r.media_source_id), name: str(r.name), container: str(r.container), playable: r.playable };
      }),
    modified_at: optionalString(value.modified_at) };
}
function obj(v: unknown) { return isRecord(v) ? v : invalidDto(); }
function str(v: unknown) { return typeof v === 'string' ? v : invalidDto(); }
function optionalString(v: unknown) { return v == null ? undefined : str(v); }
function optionalNumber(v: unknown) { return v == null ? undefined : typeof v === 'number' && Number.isFinite(v) ? v : invalidDto(); }
function array(v: unknown): unknown[] { return v == null ? [] : Array.isArray(v) ? v : invalidDto(); }
function parseStream(v: unknown): StreamDto {
  const r = obj(v); const stream: StreamDto = {};
  for (const key of ['Type', 'Codec', 'Profile', 'ChannelLayout', 'Language'] as const) stream[key] = optionalString(r[key]);
  for (const key of ['Index', 'Width', 'Height', 'BitRate', 'BitDepth', 'Channels', 'SampleRate'] as const) stream[key] = optionalNumber(r[key]);
  for (const key of ['IsDefault', 'IsForced', 'IsExternal'] as const) { if (r[key] != null && typeof r[key] !== 'boolean') return invalidDto(); stream[key] = r[key] as boolean | undefined; }
  return stream;
}
export function parseSimilar(v: unknown): SimilarDto[] {
  return array(obj(v).Items).map(value => { const r = obj(value); const tags = r.ImageTags == null ? {} : obj(r.ImageTags);
    if (Object.values(tags).some(v => typeof v !== 'string') || !/^[1-9]\d*$/u.test(str(r.Id))) return invalidDto();
    return { Id: str(r.Id), Name: str(r.Name), ImageTags: tags as Record<string, string>, ProductionYear: optionalNumber(r.ProductionYear), RunTimeTicks: optionalNumber(r.RunTimeTicks), CommunityRating: optionalNumber(r.CommunityRating) };
  });
}

export function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function invalidDto(): never {
  throw new Error('服务响应格式不正确');
}

function isCount(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0;
}

export function parseAuthStatus(value: unknown): AuthStatusDto {
  if (!isRecord(value) || typeof value.initialized !== 'boolean') return invalidDto();
  return { initialized: value.initialized };
}

export function parseUser(value: unknown): UserDto {
  if (!isRecord(value) || typeof value.Id !== 'string' || !value.Id
    || typeof value.Name !== 'string' || typeof value.ServerId !== 'string'
    || typeof value.ServerName !== 'string' || !isRecord(value.Policy)
    || typeof value.Policy.IsAdministrator !== 'boolean') return invalidDto();
  return {
    Id: value.Id, Name: value.Name, ServerId: value.ServerId, ServerName: value.ServerName,
    Policy: { IsAdministrator: value.Policy.IsAdministrator },
  };
}

export function parseLogin(value: unknown): LoginDto {
  if (!isRecord(value) || typeof value.AccessToken !== 'string' || !value.AccessToken
    || typeof value.ServerId !== 'string') return invalidDto();
  return { AccessToken: value.AccessToken, ServerId: value.ServerId, User: parseUser(value.User) };
}

export function parseLibraries(value: unknown): LibrariesDto {
  if (!isRecord(value) || (value.items !== null && !Array.isArray(value.items)) || !isCount(value.total)) return invalidDto();
  // Go marshals an empty, nil library slice as null, not [].
  if (value.items === null) return { items: null, total: value.total };
  const items = value.items.map((item: unknown): LibraryDto => {
    if (!isRecord(item) || !isCount(item.Id) || item.Id === 0
      || typeof item.Name !== 'string' || typeof item.Path !== 'string') return invalidDto();
    const library: LibraryDto = { Id: item.Id, Name: item.Name, Path: item.Path };
    if (item.Paths !== undefined && item.Paths !== null) {
      if (!Array.isArray(item.Paths) || item.Paths.some((path: unknown) => typeof path !== 'string' || !path.trim())) return invalidDto();
      library.Paths = [...item.Paths] as string[];
    }
    if (item.ProxyHeaders !== undefined && item.ProxyHeaders !== null) {
      if (!isRecord(item.ProxyHeaders) || Object.values(item.ProxyHeaders).some(value => typeof value !== 'string')) return invalidDto();
      library.ProxyHeaders = Object.fromEntries(Object.entries(item.ProxyHeaders)) as Record<string, string>;
    }
    if (item.SourceType !== undefined) { if (item.SourceType !== 'nfo_directory' && item.SourceType !== 'avdb_javdb') return invalidDto(); library.SourceType = item.SourceType; }
    if (item.Enabled !== undefined) { if (typeof item.Enabled !== 'boolean') return invalidDto(); library.Enabled = item.Enabled; }
    if (item.ProxyEnabled !== undefined) { if (typeof item.ProxyEnabled !== 'boolean') return invalidDto(); library.ProxyEnabled = item.ProxyEnabled; }
    if (item.ResolveRedirects !== undefined) { if (typeof item.ResolveRedirects !== 'boolean') return invalidDto(); library.ResolveRedirects = item.ResolveRedirects; }
    if (item.auto_scrape_new !== undefined) { if (typeof item.auto_scrape_new !== 'boolean') return invalidDto(); library.AutoScrapeNew = item.auto_scrape_new; }
    if (item.Revision !== undefined) { if (!isCount(item.Revision)) return invalidDto(); library.Revision = item.Revision; }
    if (item.Type !== undefined) { if (!['movies', 'tvshows', 'mixed', ''].includes(String(item.Type))) return invalidDto(); library.Type = item.Type as LibraryDto['Type']; }
    return library;
  });
  return { items, total: value.total };
}

export function parseStatus(value: unknown): StatusDto {
  if (!isRecord(value) || !isCount(value.success) || !isCount(value.manual)
    || !isCount(value.pending) || !isCount(value.incompatible)) return invalidDto();
  return { success: value.success, manual: value.manual, pending: value.pending, incompatible: value.incompatible };
}

export function parseItemsTotal(value: unknown): number {
  if (!isRecord(value) || (value.items !== null && !Array.isArray(value.items)) || !isCount(value.total)) return invalidDto();
  return value.total;
}
