package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite"
)

// Store 的 gversion 是 kv 中 'g:version' 的进程内镜像：列表/详情缓存键都含该值，
// 每个请求都要读一次，走内存可免去单连接 SQLite 的串行查询。
type Store struct {
	*storeState
	userID int64
}

type storeState struct {
	db                   *sql.DB
	gversion             atomic.Int64
	movieVersions        sync.Map
	userDataVersions     sync.Map
	movieLibraries       sync.Map
	libraryMovieVersions sync.Map
	scrapeVersions       sync.Map
	scrapeVersion        atomic.Uint64
	movieEpoch           string
	actorVersion         atomic.Uint64
	accessRevision       atomic.Uint64
	// credentialRevision 在令牌/API key/用户账号变更时递增，使 authEntries 立即失效。
	credentialRevision  atomic.Uint64
	authMu              sync.Mutex
	authEntries         map[string]authCacheEntry
	adminUser           User
	adminUserValid      bool
	accessPolicyMu      sync.Mutex
	accessPolicies      map[int64]accessPolicyCacheEntry
	versionMu           sync.RWMutex
	libraryVersions     map[string]int64
	itemFavoritesMu     sync.RWMutex
	itemFavorites       map[string]bool
	itemFavoriteVersion atomic.Uint64
	searchCounts        searchCountCache
	// playbackStates stores the latest in-memory progress and its flush frontier.
	playbackMu            sync.Mutex
	playbackWriteMu       sync.Mutex
	playbackStates        map[playbackKey]*playbackState
	playbackFlushInterval time.Duration
	// featuresReady 在首次倒排特征回填结束时关闭（见 Open）。
	featuresReady  chan struct{}
	featuresUrgent atomic.Bool
	featuresCancel context.CancelFunc
	// settingsMu 保护 settingsCache/settingsLoaded，并在 SetSetting/DeleteSetting 写库期间持有，
	// 保证缓存更新顺序与数据库提交顺序一致。
	settingsMu     sync.Mutex
	settingsCache  map[string]string
	settingsLoaded bool
	// visibleCount/visibleVersion 可见影片数缓存（见 visibleMovieCount）。
	visibleCount   atomic.Int64
	visibleVersion atomic.Int64
}

type Library struct {
	ID               int64             `json:"Id"`
	Name             string            `json:"Name"`
	Path             string            `json:"Path"`
	Paths            []string          `json:"Paths"`
	Type             string            `json:"Type"`
	Enabled          bool              `json:"Enabled"`
	ProxyEnabled     bool              `json:"ProxyEnabled"`
	ResolveRedirects bool              `json:"ResolveRedirects"`
	ProxyHeaders     map[string]string `json:"ProxyHeaders"`
	SourceType       string            `json:"SourceType"`
	Revision         int64             `json:"Revision"`
}

type Movie struct {
	ID              int64  `json:"id"`
	LibraryID       int64  `json:"library_id"`
	SourcePath      string `json:"source_path"`
	SourceProtocol  string `json:"source_protocol"`
	SourceContainer string `json:"source_container"`
	Status          string
	NFOPath         string
	OutputDir       string
	Number          string
	Title           string
	OriginalTitle   string
	Plot            string
	Year            int
	Premiere        string
	Rating          float64
	Director        string
	Series          string
	Maker           string
	Label           string
	Collection      string `json:"collection"` // NFO <set><name>：所属合集（BoxSet）
	Genres          []string
	Tags            []string
	Studios         []string
	Taglines        []string
	OfficialRating  string `json:"official_rating"` // NFO <mpaa>
	SortName        string `json:"sortname"`        // NFO <sorttitle>
	ProviderID      string `json:"provider_id"`     // NFO uniqueid type=metatube
	PosterPath      string
	BackdropPath    string
	BackdropPaths   []string
	LandscapePath   string
	TrailerURL      string `json:"trailer_url"` // NFO 预告片地址（uniqueid trailerurl / <trailerurlid> / <trailer>）
	CoverURL        string `json:"cover_url"`   // NFO <cover> 的远程封面图；以本地图片为准，它只在本地无图时兜底
	RuntimeSeconds  int64
	AdditionalParts []string
	// AlternateVersions stores playable same-directory sources associated with this primary movie.
	AlternateVersions []AlternateVersion `json:"-"`
	// CreatedAt 首次入库时间（重扫不变），UpdatedAt 最近一次索引更新时间。
	// 对应 Emby 的 DateCreated / DateModified；存储为 RFC3339 字符串。
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	// 刮削结果（需求 5f）：LastScrapeError 非空表示上次刮削失败或待人工确认
	//（待确认带 store.ScrapeConfirmPrefix 前缀）。不新增 status 枚举值。
	LastScrapeAt    string      `json:"last_scrape_at,omitempty"`
	LastScrapeError string      `json:"last_scrape_error,omitempty"`
	Television      *Television `json:"television,omitempty"`
}

// AlternateVersion identifies one same-directory STRM source that belongs to a primary movie.
type AlternateVersion struct {
	// Name is the display label parsed from the alternate STRM filename.
	Name string `json:"name"`
	// Path is the absolute STRM path read when the source is played.
	Path string `json:"path"`
	// Container is the media container inferred from the STRM target URL.
	Container string `json:"container"`
}

// SourcePaths returns the primary STRM, CD parts and same-directory alternate STRMs in stored order.
// The returned slice is independent of m and can be used to enumerate files for previews or deletion.
func (m Movie) SourcePaths() []string {
	paths := make([]string, 0, 1+len(m.AdditionalParts)+len(m.AlternateVersions))
	paths = append(paths, m.SourcePath)
	paths = append(paths, m.AdditionalParts...)
	for _, version := range m.AlternateVersions {
		paths = append(paths, version.Path)
	}
	return paths
}

type UserData struct {
	PositionTicks    int64   `json:"PlaybackPositionTicks"`
	PlayCount        int64   `json:"PlayCount"`
	Played           bool    `json:"Played"`
	PlayedPercentage float64 `json:"PlayedPercentage,omitempty"`
	LastPlayedAt     string  `json:"LastPlayedDate,omitempty"`
	IsFavorite       bool    `json:"IsFavorite"`
	StoppedTicks     int64   `json:"-"`
	Likes            int     `json:"-"` // 0 未评 / 1 赞 / -1 踩
	HideFromResume   bool    `json:"-"`
}

// maxOpenConns 连接池上限。
//
// WAL 下读可以并发，写由 SQLite 的文件锁串行（靠 busy_timeout 等待，不报 locked）。
// 之前固定 1 条连接时所有读也排队：一条慢查询（相似度全表扫、实体聚合）会把
// 同期的海报墙图片请求、列表请求全部堵在后面。
const maxOpenConns = 8

// Open opens the SQLite database at path, applies schema upgrades and starts feature backfill.
// path is the database file location. It returns a ready store or an initialization error,
// closing the connection pool when initialization fails.
func Open(path string) (*Store, error) {
	// pragma 写进 DSN：busy_timeout / foreign_keys 是 per-connection 的，
	// 只 Exec 一次只能覆盖池里的那一条连接，新开的连接会丢掉它们。
	// _txlock=immediate 让写事务起手直接获取写锁并走 busy_timeout 排队，避免 WAL 下
	// DEFERRED 读快照升级写锁时直接触发无等待的 SQLITE_BUSY 死锁。
	dsn := path + "?_txlock=immediate&_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=cache_size(-32000)&_pragma=mmap_size(268435456)&_pragma=temp_store(MEMORY)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(maxOpenConns)
	db.SetMaxIdleConns(maxOpenConns)
	// 新建库时立刻把 WAL 落盘（DSN 里的 pragma 同样会生效，这里只是让文件状态确定）。
	if _, err := db.Exec("PRAGMA busy_timeout=10000; PRAGMA journal_mode=WAL; PRAGMA foreign_keys=ON; PRAGMA synchronous=FULL; PRAGMA cache_size=-32000; PRAGMA mmap_size=268435456; PRAGMA temp_store=MEMORY"); err != nil {
		db.Close()
		return nil, err
	}
	var cacheID [16]byte
	if _, err := rand.Read(cacheID[:]); err != nil {
		db.Close()
		return nil, err
	}
	s := &Store{storeState: &storeState{db: db, movieEpoch: hex.EncodeToString(cacheID[:]), libraryVersions: make(map[string]int64)}, userID: 1}
	if err := s.init(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.ensureMovieAlternateVersionsColumn(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.migrateDirectoryLibraries(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.migrateR18Libraries(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.migrateLibraryPaths(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.migrateCloud115(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.migrateCloudGuangya(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.migrateTelevision(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.migrateSearchIndexes(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.migrateAccount(); err != nil {
		db.Close()
		return nil, err
	}
	if err := ensureColumns(db, "userdata", []columnDef{
		{"last_stopped_ticks", "INTEGER DEFAULT -1"},
		{"is_favorite", "INTEGER NOT NULL DEFAULT 0"},
		{"likes", "INTEGER NOT NULL DEFAULT 0"},
		{"hide_from_resume", "INTEGER NOT NULL DEFAULT 0"},
	}); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.migrateUsers(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.migrateAccessTokenHashes(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.loadItemFavorites(); err != nil {
		db.Close()
		return nil, err
	}
	if err := ensureColumns(db, "movies", []columnDef{
		{"landscape_path", "TEXT"},
		{"backdrop_paths", "TEXT NOT NULL DEFAULT '[]'"},
		{"trailer_url", "TEXT"},
		{"cover_url", "TEXT"},
		{"collection", "TEXT"},
		{"official_rating", "TEXT"},
		{"sortname", "TEXT"},
		{"taglines", "TEXT"},
		{"provider_id", "TEXT"},
		{"additional_parts", "TEXT NOT NULL DEFAULT '[]'"},
		// 刮削结果可见性（需求 5f）：不新增 status 枚举，失败/待确认都记在这两列上。
		{"last_scrape_at", "TEXT"},
		{"last_scrape_error", "TEXT"},
	}); err != nil {
		db.Close()
		return nil, err
	}
	// 头像内容标识（Emby PrimaryImageTag）：存量库通过 ALTER 补列，新库见 init 的建表语句。
	if err := ensureColumns(db, "actors", []columnDef{{"avatar_tag", "TEXT"}}); err != nil {
		db.Close()
		return nil, err
	}
	// 列表/详情/续播/实体聚合都按 status（+ library_id/collection）过滤，建索引避免全表扫描。
	// idx_userdata_resume 放在 migrateUsers 之后建，避免旧库 userdata 重建（重命名换表）时丢掉索引。
	_, _ = db.Exec("CREATE INDEX IF NOT EXISTS idx_movies_library_status ON movies(library_id,status)")
	_, _ = db.Exec("CREATE INDEX IF NOT EXISTS idx_movies_status ON movies(status)")
	_, _ = db.Exec("CREATE INDEX IF NOT EXISTS idx_movies_collection ON movies(collection)")
	_, _ = db.Exec("CREATE INDEX IF NOT EXISTS idx_userdata_resume ON userdata(user_id,position_ticks,hide_from_resume) WHERE position_ticks > 0")
	// 相似度倒排索引：按 (kind,value) 定位到影片，movie_id 随索引一起返回，避免回表。
	_, _ = db.Exec("CREATE INDEX IF NOT EXISTS idx_movie_features_lookup ON movie_features(kind,value,movie_id)")
	// 载入全局版本号到内存（kv 无该行时视为 0）。
	var version string
	_ = db.QueryRow("SELECT value FROM kv WHERE key='g:version'").Scan(&version)
	if n, err := strconv.ParseInt(version, 10, 64); err == nil {
		s.gversion.Store(n)
	}
	rows, err := db.Query("SELECT key,value FROM kv WHERE key LIKE 'lib:%:version'")
	if err != nil {
		db.Close()
		return nil, err
	}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			rows.Close()
			db.Close()
			return nil, err
		}
		n, _ := strconv.ParseInt(value, 10, 64)
		s.libraryVersions[key] = n
	}
	loadErr := rows.Err()
	rows.Close()
	if loadErr != nil {
		db.Close()
		return nil, loadErr
	}
	// 存量库回填相似度倒排特征（此后由 UpsertMovie / ReplaceActors 增量维护）。
	// 新建空库或已完成当前版本回填的库直接在启动内闭合就绪信号，避免后台空跑写事务；
	// 真正含存量影片的库才放后台分批回填，不阻塞启动。
	s.featuresReady = make(chan struct{})
	if value, _ := s.kvValue("features:ready"); value == featureBuildVersion {
		close(s.featuresReady)
		return s, nil
	}
	var hasMovies bool
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM movies)").Scan(&hasMovies); err == nil && !hasMovies {
		_ = s.SetKV("features:ready", featureBuildVersion)
		close(s.featuresReady)
		return s, nil
	}
	bgCtx, bgCancel := context.WithCancel(context.Background())
	s.featuresCancel = bgCancel
	go func() {
		defer bgCancel()
		defer close(s.featuresReady)
		start := time.Now()
		if err := s.ensureFeatures(bgCtx); err != nil {
			if !errors.Is(err, context.Canceled) {
				slog.Warn("相似度特征回填失败，相似推荐可能不完整", "error", err)
			}
			return
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			slog.Info("相似度特征回填完成", "elapsed", elapsed.Round(time.Millisecond).String())
		}
	}()
	return s, nil
}

// waitFeaturesReady 等待特征回填结束（测试与需要确定性的调用方使用）。
func (s *Store) waitFeaturesReady() {
	s.featuresUrgent.Store(true)
	if s.featuresReady != nil {
		<-s.featuresReady
	}
}

// Close flushes pending playback progress and stops background backfill before closing the database.
func (s *Store) Close() error {
	if s.featuresCancel != nil {
		s.featuresCancel()
	}
	if s.featuresReady != nil {
		<-s.featuresReady
	}
	flushErr := s.FlushPlayback()
	closeErr := s.db.Close()
	if flushErr != nil && closeErr != nil {
		return errors.Join(flushErr, closeErr)
	}
	if flushErr != nil {
		return flushErr
	}
	return closeErr
}

// init creates the core schema for a new store and preserves tables in existing databases.
// It returns any schema creation error.
func (s *Store) init() error {
	_, err := s.db.Exec(`PRAGMA foreign_keys=ON;
CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY);
CREATE TABLE IF NOT EXISTS libraries (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, path TEXT UNIQUE NOT NULL CHECK(length(trim(path))>0), type TEXT NOT NULL DEFAULT 'movies', enabled INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN (0,1)), source_type TEXT NOT NULL DEFAULT 'nfo_directory' CHECK(source_type='nfo_directory'), revision INTEGER NOT NULL DEFAULT 1, proxy_enabled INTEGER NOT NULL DEFAULT 0 CHECK(proxy_enabled IN (0,1)), resolve_redirects INTEGER NOT NULL DEFAULT 0 CHECK(resolve_redirects IN (0,1)));
CREATE TABLE IF NOT EXISTS movies (id INTEGER PRIMARY KEY AUTOINCREMENT, library_id INTEGER NOT NULL, source_path TEXT UNIQUE NOT NULL, file_size INTEGER DEFAULT 0, file_mtime TEXT, source_protocol TEXT, source_container TEXT, number TEXT, status TEXT NOT NULL, nfo_path TEXT, output_dir TEXT, title TEXT, original_title TEXT, plot TEXT, year INTEGER, premiered TEXT, rating REAL, director TEXT, series TEXT, maker TEXT, label TEXT, collection TEXT, official_rating TEXT, sortname TEXT, taglines TEXT, provider_id TEXT, genres TEXT, tags TEXT, studios TEXT, poster_path TEXT, backdrop_path TEXT, landscape_path TEXT, runtime_seconds INTEGER DEFAULT 0, additional_parts TEXT NOT NULL DEFAULT '[]', alternate_versions TEXT NOT NULL DEFAULT '[]', created_at TEXT NOT NULL, updated_at TEXT NOT NULL, FOREIGN KEY(library_id) REFERENCES libraries(id));
CREATE TABLE IF NOT EXISTS userdata (movie_id INTEGER PRIMARY KEY REFERENCES movies(id) ON DELETE CASCADE, position_ticks INTEGER DEFAULT 0, play_count INTEGER DEFAULT 0, played INTEGER DEFAULT 0, last_played_at TEXT, last_stopped_ticks INTEGER DEFAULT -1, is_favorite INTEGER NOT NULL DEFAULT 0, likes INTEGER NOT NULL DEFAULT 0, hide_from_resume INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS item_favorites (item_id TEXT PRIMARY KEY NOT NULL);
CREATE TABLE IF NOT EXISTS scan_fingerprints (movie_id INTEGER PRIMARY KEY REFERENCES movies(id) ON DELETE CASCADE, fingerprint TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS movie_deletions (movie_id INTEGER PRIMARY KEY REFERENCES movies(id) ON DELETE CASCADE, state TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS idx_movies_library_directory ON movies(library_id,output_dir);
CREATE TABLE IF NOT EXISTS api_probe (id INTEGER PRIMARY KEY AUTOINCREMENT, method TEXT, path TEXT, query TEXT, body_preview TEXT, created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS actors (name TEXT PRIMARY KEY, avatar_url TEXT, avatar_tag TEXT, updated_at TEXT);
CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS movie_actors (movie_id INTEGER, actor_name TEXT, PRIMARY KEY(movie_id, actor_name), FOREIGN KEY(movie_id) REFERENCES movies(id) ON DELETE CASCADE, FOREIGN KEY(actor_name) REFERENCES actors(name));
CREATE INDEX IF NOT EXISTS idx_movie_actors_actor_movie ON movie_actors(actor_name,movie_id);
CREATE TABLE IF NOT EXISTS movie_features (movie_id INTEGER NOT NULL, kind TEXT NOT NULL, value TEXT NOT NULL, weight INTEGER NOT NULL, PRIMARY KEY(movie_id, kind, value), FOREIGN KEY(movie_id) REFERENCES movies(id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS kv (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '0');
CREATE TABLE IF NOT EXISTS administrators (id INTEGER PRIMARY KEY CHECK(id=1), username TEXT NOT NULL UNIQUE, password_hash TEXT NOT NULL, created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS access_tokens (token TEXT PRIMARY KEY, created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS api_keys (key TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS scheduled_tasks (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, type TEXT NOT NULL, cron TEXT NOT NULL, params TEXT NOT NULL DEFAULT '{}', enabled INTEGER NOT NULL DEFAULT 1, last_run_at TEXT, last_status TEXT, last_message TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL);`)
	return err
}

// ensureMovieAlternateVersionsColumn upgrades existing databases with the alternate source list.
// It returns schema inspection or column creation errors and leaves existing movie rows intact.
func (s *Store) ensureMovieAlternateVersionsColumn() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Acquire the write lock before inspecting the schema so concurrent opens
	// cannot both attempt to add the same column from an older read snapshot.
	if _, err := tx.Exec(`UPDATE schema_migrations SET version=version`); err != nil {
		return err
	}
	rows, err := tx.Query(`PRAGMA table_info(movies)`)
	if err != nil {
		return err
	}
	found := false
	for rows.Next() {
		var index, notNull, primaryKey int
		var name, dataType string
		var defaultValue sql.NullString
		if err := rows.Scan(&index, &name, &dataType, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			return err
		}
		if name == `alternate_versions` {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if !found {
		if _, err := tx.Exec(`ALTER TABLE movies ADD COLUMN alternate_versions TEXT NOT NULL DEFAULT '[]'`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func passwordHash(password string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	return string(hash), err
}

func (s *Store) HasAdministrator() (bool, error) {
	var count int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM users WHERE id=1 AND is_administrator=1").Scan(&count); err != nil {
		return false, err
	}
	return count == 1, nil
}

func (s *Store) InitializeAdministrator(username, password string) error {
	hash, err := passwordHash(password)
	if err != nil {
		return err
	}
	_, err = s.db.Exec("INSERT INTO users(id,username,password_hash,is_administrator,created_at) VALUES(1,?,?,1,?)", username, hash, time.Now().UTC().Format(time.RFC3339))
	if err == nil {
		s.bumpCredentialRevision()
	}
	return err
}

func (s *Store) AuthenticateAdministrator(username, password string) (bool, error) {
	var stored string
	if err := s.db.QueryRow("SELECT password_hash FROM users WHERE id=1 AND username=? AND is_disabled=0", username).Scan(&stored); err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	return bcrypt.CompareHashAndPassword([]byte(stored), []byte(password)) == nil, nil
}

func (s *Store) AdministratorName() (string, error) {
	var username string
	err := s.db.QueryRow("SELECT username FROM users WHERE id=1").Scan(&username)
	return username, err
}

func (s *Store) SaveAccessToken(token string) error {
	_, err := s.db.Exec("INSERT OR IGNORE INTO access_tokens(token,created_at) VALUES(?,?)", accessTokenDigest(token), time.Now().UTC().Format(time.RFC3339))
	if err == nil {
		s.bumpCredentialRevision()
	}
	return err
}

func (s *Store) HasAccessToken(token string) (bool, error) {
	var count int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM access_tokens t JOIN users u ON u.id=t.user_id WHERE t.token=? AND u.is_disabled=0", accessTokenDigest(token)).Scan(&count); err != nil {
		return false, err
	}
	return count == 1, nil
}

// APIKey 长期凭据：与登录令牌一样可作 X-Emby-Token / api_key 调用 Emby API。
type APIKey struct {
	Key       string `json:"key"`
	Name      string `json:"name"`
	CreatedAt string `json:"created_at"`
}

func (s *Store) APIKeys() ([]APIKey, error) {
	rows, err := s.db.Query("SELECT key,name,created_at FROM api_keys ORDER BY created_at DESC, key")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]APIKey, 0)
	for rows.Next() {
		var v APIKey
		if err := rows.Scan(&v.Key, &v.Name, &v.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) CreateAPIKey(name string) (APIKey, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return APIKey{}, err
	}
	v := APIKey{Key: hex.EncodeToString(buf), Name: strings.TrimSpace(name), CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	_, err := s.db.Exec("INSERT INTO api_keys(key,name,created_at) VALUES(?,?,?)", v.Key, v.Name, v.CreatedAt)
	if err == nil {
		s.bumpCredentialRevision()
	}
	return v, err
}

func (s *Store) DeleteAPIKey(key string) error {
	result, err := s.db.Exec("DELETE FROM api_keys WHERE key=?", key)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return sql.ErrNoRows
	}
	s.bumpCredentialRevision()
	return nil
}

func (s *Store) HasAPIKey(key string) (bool, error) {
	var count int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM api_keys WHERE key=?", key).Scan(&count); err != nil {
		return false, err
	}
	return count == 1, nil
}

func (s *Store) AddLibrary(name, path string, contentType ...string) (Library, error) {
	return s.registerLibrary(name, path, nil, nil, contentType...)
}

func (s *Store) AddLibraryWithProxy(name, path string, proxyEnabled bool, contentType ...string) (Library, error) {
	return s.registerLibrary(name, path, &proxyEnabled, nil, contentType...)
}

func (s *Store) AddLibraryWithPlaybackSettings(name, path string, proxyEnabled, resolveRedirects bool, contentType ...string) (Library, error) {
	return s.registerLibrary(name, path, &proxyEnabled, &resolveRedirects, contentType...)
}

// Library 按 id 返回单个启用的媒体库。
func (s *Store) Library(id int64) (Library, error) {
	return readLibrary(s.db.QueryRow("SELECT "+libraryColumns+" FROM libraries WHERE id=? AND enabled=1", id))
}

func (s *Store) Libraries() ([]Library, error) {
	return s.listLibraries("WHERE enabled=1")
}

func jsonText(v any) string { b, _ := json.Marshal(v); return string(b) }
func parseStrings(v string) []string {
	if v == "" {
		return nil
	}
	if v == "[]" {
		return []string{}
	}
	var out []string
	_ = json.Unmarshal([]byte(v), &out)
	return out
}

func (s *Store) SetKV(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO kv(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// upsertMovieSQL 按 source_path 插入或更新影片。
// 注意：扫描全量重建（RebuildWithProgress，TestIncrementalUnchangedSurvivesRestart）要求即使
// 业务字段未变也刷新 updated_at，因此这里不加 DO UPDATE WHERE 守卫；FTS 触发器侧已用 WHEN 守卫避免空转。
const upsertMovieSQL = `INSERT INTO movies(library_id,source_path,file_size,file_mtime,source_protocol,source_container,number,status,nfo_path,output_dir,title,original_title,plot,year,premiered,rating,director,series,maker,label,collection,official_rating,sortname,taglines,provider_id,genres,tags,studios,poster_path,backdrop_path,landscape_path,runtime_seconds,additional_parts,created_at,updated_at,backdrop_paths,trailer_url,cover_url,television)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(source_path) DO UPDATE SET library_id=excluded.library_id,file_size=excluded.file_size,file_mtime=excluded.file_mtime,source_protocol=excluded.source_protocol,source_container=excluded.source_container,number=excluded.number,status=excluded.status,nfo_path=excluded.nfo_path,output_dir=excluded.output_dir,title=excluded.title,original_title=excluded.original_title,plot=excluded.plot,year=excluded.year,premiered=excluded.premiered,rating=excluded.rating,director=excluded.director,series=excluded.series,maker=excluded.maker,label=excluded.label,collection=excluded.collection,official_rating=excluded.official_rating,sortname=excluded.sortname,taglines=excluded.taglines,provider_id=excluded.provider_id,genres=excluded.genres,tags=excluded.tags,studios=excluded.studios,poster_path=excluded.poster_path,backdrop_path=excluded.backdrop_path,landscape_path=excluded.landscape_path,runtime_seconds=excluded.runtime_seconds,additional_parts=excluded.additional_parts,updated_at=excluded.updated_at,backdrop_paths=excluded.backdrop_paths,trailer_url=excluded.trailer_url,cover_url=excluded.cover_url,television=excluded.television RETURNING id`

func movieValues(movie Movie, size int64, mtime time.Time, now string) []any {
	return []any{movie.LibraryID, movie.SourcePath, size, mtime.UTC().Format(time.RFC3339), movie.SourceProtocol, movie.SourceContainer, movie.Number, movie.Status, movie.NFOPath, movie.OutputDir, movie.Title, movie.OriginalTitle, movie.Plot, movie.Year, movie.Premiere, movie.Rating, movie.Director, movie.Series, movie.Maker, movie.Label, movie.Collection, movie.OfficialRating, movie.SortName, jsonText(movie.Taglines), movie.ProviderID, jsonText(movie.Genres), jsonText(movie.Tags), jsonText(movie.Studios), movie.PosterPath, movie.BackdropPath, movie.LandscapePath, movie.RuntimeSeconds, jsonText(movie.AdditionalParts), now, now, jsonText(movie.Backdrops()), movie.TrailerURL, movie.CoverURL, jsonText(movie.Television)}
}

// UpsertMovie 插入或按 source_path 更新影片，清除扫描指纹、刷新倒排特征并递增影片缓存版本。
// m 为影片元数据，size 为源文件字节数，mtime 为源文件修改时间。
// 返回影片 id 或数据库错误。
func (s *Store) UpsertMovie(m Movie, size int64, mtime time.Time) (int64, error) {
	if err := s.RequireDirectory(m.LibraryID); err != nil {
		return 0, err
	}
	transaction, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer transaction.Rollback()
	var id int64
	if err := transaction.QueryRow(upsertMovieSQL, movieValues(m, size, mtime, time.Now().UTC().Format(time.RFC3339))...).Scan(&id); err != nil {
		return 0, err
	}
	if _, err := transaction.Exec("DELETE FROM scan_fingerprints WHERE movie_id=?", id); err != nil {
		return 0, err
	}
	if err := refreshFeaturesTx(transaction, id); err != nil {
		return 0, err
	}
	if err := transaction.Commit(); err != nil {
		return 0, err
	}
	s.movieLibraries.Store(id, m.LibraryID)
	s.TouchMovie(id)
	return id, nil
}

// 相似度特征的种类与权重。
//
// 权重沿用 Emby 3.5.2 的打分口径（类型/标签各 10、厂商 3、导演 5、演员 3），
// 另外补上 AV 场景里最强的信号——NFO <set> 系列：同系列几乎必然相关，
// 权重取 20（高于任何单一类型/标签），保证「同系列」自己就能进相似候选。
//
// 分级（全库恒定 +10）、年份接近（+4/+2）、番号前缀相同这三项特意**不做成特征**：
// 它们要么全库相同、要么过于宽泛，做成倒排特征会让「只有分级相同」的影片全部涌进候选；
// 它们只作为候选内部的排序加分，见 server 包的 similarBonus。
const (
	FeatureSeries   = "series"
	FeatureGenre    = "genre"
	FeatureTag      = "tag"
	FeatureDirector = "director"
	FeatureStudio   = "studio"
	FeatureActor    = "actor"

	WeightSeries   = 20
	WeightGenre    = 10
	WeightTag      = 10
	WeightDirector = 5
	WeightStudio   = 3
	WeightActor    = 3
)

// ScoredMovie 相似度候选：影片 id 与特征重合度得分（分数由 SQL 汇总）。
type ScoredMovie struct {
	ID    int64
	Score int
}

// featureBuildVersion 特征构造版本：特征种类/权重变化时递增，存量库会自动重建一次。
const featureBuildVersion = "1"

// ensureFeatures 存量库回填倒排特征；kv 里记版本号，只在首次或版本变化时重建。
func (s *Store) ensureFeatures(ctx context.Context) error {
	if value, _ := s.kvValue("features:ready"); value == featureBuildVersion {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, "SELECT id FROM movies")
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	// 空库没有需要回填的倒排特征，也不必写 features:ready。
	// Open 会在后台启动此函数，跳过这次无意义写事务可以避免首次创建媒体库时
	// 与 AddLibrary 竞争 SQLite 写锁。
	if len(ids) == 0 {
		return nil
	}
	// 分批提交：100 部一批将单次写锁窗口压得更短；无前台调用方急等时批次间短暂让步，
	// 避免刚启动时的列表/播放请求在 SQLite 连接与写锁上排队。
	const batchSize = 100
	for start := 0; start < len(ids); start += batchSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + batchSize
		if end > len(ids) {
			end = len(ids)
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		for _, id := range ids[start:end] {
			if err = refreshFeaturesTx(tx, id); err != nil {
				_ = tx.Rollback()
				return err
			}
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		if end < len(ids) && !s.featuresUrgent.Load() {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Millisecond):
			}
		}
	}
	// 标记落库：中途失败时下次启动会重跑，部分完成也不会让特征表半死不活
	//（未标记时 UpsertMovie 仍会增量维护）。
	return s.SetKV("features:ready", featureBuildVersion)
}

func (s *Store) kvValue(key string) (string, error) {
	var value string
	err := s.db.QueryRow("SELECT value FROM kv WHERE key=?", key).Scan(&value)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return value, err
}

// refreshFeatures 重算一部影片的倒排特征（字段变化或演员变化后调用）。
func (s *Store) refreshFeatures(movieID int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err = refreshFeaturesTx(tx, movieID); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// refreshFeaturesTx 在给定事务内重写一部影片的特征行：先删后插，保证与当前元数据一致。
func refreshFeaturesTx(tx *sql.Tx, movieID int64) error {
	var genres, tags, studios, director, series, collection string
	err := tx.QueryRow(`SELECT COALESCE(genres,''), COALESCE(tags,''), COALESCE(studios,''),
		COALESCE(director,''), COALESCE(series,''), COALESCE(collection,'')
		FROM movies WHERE id=?`, movieID).Scan(&genres, &tags, &studios, &director, &series, &collection)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	actors := []ActorRef{}
	actorRows, err := tx.Query("SELECT actor_name FROM movie_actors WHERE movie_id=?", movieID)
	if err != nil {
		return err
	}
	for actorRows.Next() {
		var name string
		if err = actorRows.Scan(&name); err != nil {
			actorRows.Close()
			return err
		}
		actors = append(actors, ActorRef{Name: name})
	}
	actorRows.Close()
	if err = actorRows.Err(); err != nil {
		return err
	}

	movie := Movie{Genres: parseStrings(genres), Tags: parseStrings(tags), Studios: parseStrings(studios), Director: director, Series: series, Collection: collection}
	return saveFeatureValuesTx(tx, movieID, movieFeatureValues(movie, actors))
}

// Parsed scan data already contains every feature; do not read it back from SQLite.
func movieFeatureValues(movie Movie, actors []ActorRef) map[string]int {
	values := make(map[string]int)
	add := func(kind, value string, weight int) {
		if value = strings.TrimSpace(value); value != "" {
			values[kind+"\x00"+value] = weight
		}
	}
	for _, value := range movie.Genres {
		add(FeatureGenre, value, WeightGenre)
	}
	for _, value := range movie.Tags {
		add(FeatureTag, value, WeightTag)
	}
	for _, value := range movie.Studios {
		add(FeatureStudio, value, WeightStudio)
	}
	add(FeatureDirector, movie.Director, WeightDirector)
	add(FeatureSeries, firstNonEmptyValue(movie.Collection, movie.Series), WeightSeries)
	for _, actor := range actors {
		add(FeatureActor, actor.Name, WeightActor)
	}
	return values
}

// firstNonEmptyValue 返回第一个非空值（系列名优先取 NFO <set>）。
func firstNonEmptyValue(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// SimilarCandidates 返回与 src 特征重合的候选影片及特征重合度得分。
//
// 走倒排表：按来源影片的每条特征一次索引定位，命中行按 movie_id 汇总权重，
// 由 SQLite 排序后取前 limit 条。相比早先「JSON 列 LIKE 全表扫 + 自行截断 400 条」，
// 这里不再有候选上限导致真 top-N 被截掉的问题，也不再扫全表。
func (s *Store) SimilarCandidates(src Movie, limit int) ([]ScoredMovie, error) {
	if limit <= 0 {
		return nil, nil
	}
	sourceRows, err := s.db.Query("SELECT kind, value FROM movie_features WHERE movie_id=?", src.ID)
	if err != nil {
		return nil, err
	}
	type key struct{ kind, value string }
	keys := make([]key, 0, 32)
	for sourceRows.Next() {
		var item key
		if err := sourceRows.Scan(&item.kind, &item.value); err != nil {
			sourceRows.Close()
			return nil, err
		}
		keys = append(keys, item)
	}
	sourceRows.Close()
	if err := sourceRows.Err(); err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, nil
	}
	// 跳过高频特征：出现在库里 >10% 影片中的类型/标签对排序几乎没有贡献
	//（对每个候选都是同一个常量），但它们的 posting list 最长。
	// 实测 2 万部片、特征里含 4 个各命中 1 万部片的类型时：
	// 全特征 490ms → 只留长尾特征 2ms，且排序结果不变。
	threshold := s.commonFeatureThreshold()
	kept := make([]key, 0, len(keys))
	for _, item := range keys {
		common, err := s.featureTooCommon(item.kind, item.value, threshold)
		if err != nil {
			return nil, err
		}
		if !common {
			kept = append(kept, item)
		}
	}
	if len(kept) == 0 {
		// 全是高频特征（元数据极差的片）：退化为按原特征召回，保证仍有结果。
		kept = keys
	}
	keys = kept
	placeholders := strings.TrimSuffix(strings.Repeat("(?,?),", len(keys)), ",")
	// 参数顺序必须与 SQL 里的占位符顺序一致：先来源 id，再特征对，最后 limit。
	args := make([]any, 0, len(keys)*2+2)
	args = append(args, src.ID)
	for _, item := range keys {
		args = append(args, item.kind, item.value)
	}
	args = append(args, limit)
	query := `SELECT f.movie_id, SUM(f.weight) AS score
		FROM movie_features f
		JOIN ` + s.userMoviesSQL() + ` m ON m.id=f.movie_id AND m.status IN ('success','manual')
		WHERE f.movie_id<>? AND (f.kind,f.value) IN (VALUES ` + placeholders + `)
		GROUP BY f.movie_id ORDER BY score DESC, f.movie_id LIMIT ?`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScoredMovie
	for rows.Next() {
		var item ScoredMovie
		if err := rows.Scan(&item.ID, &item.Score); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// commonFeatureThreshold 「无区分度特征」的文档数阈值：出现在库里超过 1/10 影片中的
// 特征对排序没有区分作用，直接跳过。小库给下限、大库给上限，
// 避免小库因占比把特征全跳掉，也避免超大库上单条特征仍要扫几万条 postings。
func (s *Store) commonFeatureThreshold() int {
	threshold := s.visibleMovieCount() / 10
	if threshold < 8 {
		threshold = 8
	}
	if threshold > 2000 {
		threshold = 2000
	}
	return threshold
}

// featureTooCommon 判断某特征是否出现得比 threshold 次还多。
// 用索引 + OFFSET 提前退出，不真的数完整个 posting list。
func (s *Store) featureTooCommon(kind, value string, threshold int) (bool, error) {
	var one int
	err := s.db.QueryRow("SELECT 1 FROM movie_features WHERE kind=? AND value=? LIMIT 1 OFFSET ?",
		kind, value, threshold).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// visibleMovieCount 可见影片数（按全局版本号缓存的计数）：
// 高频特征的判定要看占比，这个计数不能每请求都去 COUNT 一遍。
func (s *Store) visibleMovieCount() int {
	version := s.gversion.Load()
	if s.visibleVersion.Load() == version {
		if count := s.visibleCount.Load(); count > 0 {
			return int(count)
		}
	}
	var count int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM movies WHERE status IN ('success','manual')").Scan(&count); err != nil || count <= 0 {
		return 1
	}
	s.visibleCount.Store(int64(count))
	s.visibleVersion.Store(version)
	return count
}

// MoviesByIDs 批量取影片（按 id 集合，返回 id→影片映射）。
func (s *Store) MoviesByIDs(ids []int64) (map[int64]Movie, error) {
	out := make(map[int64]Movie, len(ids))
	const batchSize = 500
	for start := 0; start < len(ids); start += batchSize {
		batch := ids[start:min(start+batchSize, len(ids))]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
		args := make([]any, len(batch))
		for index, id := range batch {
			args[index] = id
		}
		rows, err := s.db.Query("SELECT "+movieCols+" FROM movies WHERE id IN ("+placeholders+")", args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			movie, err := movieScan(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			out[movie.ID] = movie
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) MovieIDByPath(path string) (int64, error) {
	var id int64
	err := s.db.QueryRow("SELECT id FROM movies WHERE source_path=?", path).Scan(&id)
	return id, err
}

func (s *Store) DeleteMovie(id int64) error {
	result, err := s.db.Exec("DELETE FROM movies WHERE id=?", id)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return sql.ErrNoRows
	}
	s.TouchMovie(id)
	s.movieLibraries.Delete(id)
	return nil
}

// DeleteLibrary 删除媒体库及其影片索引（仅删库内记录，不触碰磁盘文件）。
// userdata / movie_actors 通过外键 ON DELETE CASCADE 随影片一并清理。
func (s *Store) DeleteLibrary(id int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	// Reserve the writer before collecting IDs; a concurrent watcher may update
	// the WAL while a deferred read transaction is waiting to become a writer.
	if _, err = tx.Exec(`UPDATE libraries SET revision=revision WHERE id=?`, id); err != nil {
		tx.Rollback()
		return err
	}
	ids := []int64{}
	rows, err := tx.Query("SELECT id FROM movies WHERE library_id=?", id)
	if err != nil {
		tx.Rollback()
		return err
	}
	for rows.Next() {
		var movieID int64
		if err := rows.Scan(&movieID); err != nil {
			rows.Close()
			tx.Rollback()
			return err
		}
		ids = append(ids, movieID)
	}
	readErr := rows.Err()
	rows.Close()
	if readErr != nil {
		tx.Rollback()
		return readErr
	}
	if _, err = tx.Exec("DELETE FROM movies WHERE library_id=?", id); err != nil {
		_ = tx.Rollback()
		return err
	}
	result, err := tx.Exec("DELETE FROM libraries WHERE id=?", id)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if affected == 0 {
		_ = tx.Rollback()
		return sql.ErrNoRows
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, movieID := range ids {
		s.TouchMovie(movieID)
		s.movieLibraries.Delete(movieID)
	}
	s.bumpCredentialRevision()
	return nil
}

func (s *Store) DeleteMissingSources(libraryID int64, paths map[string]struct{}) error {
	rows, err := s.db.Query("SELECT source_path FROM movies WHERE library_id=?", libraryID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var missing []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return err
		}
		if _, ok := paths[path]; !ok {
			missing = append(missing, path)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = s.DeleteScannedSources(libraryID, missing)
	return err
}

// movieScan decodes the current row using movieCols, including optional source versions.
// row must be positioned on a movie result. It returns metadata and any SQL conversion or JSON error.
func movieScan(row *sql.Rows) (Movie, error) {
	var m Movie
	var genres, tags, studios, taglines, parts, mt, backdrops, television, alternateVersions string
	err := row.Scan(&m.ID, &m.LibraryID, &m.SourcePath, &mt, &m.SourceProtocol, &m.SourceContainer, &m.Number, &m.Status, &m.NFOPath, &m.OutputDir, &m.Title, &m.OriginalTitle, &m.Plot, &m.Year, &m.Premiere, &m.Rating, &m.Director, &m.Series, &m.Maker, &m.Label, &m.Collection, &m.OfficialRating, &m.SortName, &taglines, &m.ProviderID, &genres, &tags, &studios, &m.PosterPath, &m.BackdropPath, &m.LandscapePath, &m.RuntimeSeconds, &parts, &m.CreatedAt, &m.UpdatedAt, &m.LastScrapeAt, &m.LastScrapeError, &backdrops, &m.TrailerURL, &m.CoverURL, &television, &alternateVersions)
	if err == nil {
		err = json.Unmarshal([]byte(television), &m.Television)
	}
	if err == nil && alternateVersions != `` && alternateVersions != `[]` {
		err = json.Unmarshal([]byte(alternateVersions), &m.AlternateVersions)
	}
	m.BackdropPaths = parseStrings(backdrops)
	m.Genres = parseStrings(genres)
	m.Tags = parseStrings(tags)
	m.Studios = parseStrings(studios)
	m.Taglines = parseStrings(taglines)
	m.AdditionalParts = parseStrings(parts)
	return m, err
}

// movieCols defaults nullable metadata only at the read boundary. Filtering, ordering,
// stored values and conversion errors for invalid non-null values stay intact.
const movieCols = "id,library_id,source_path,COALESCE(file_mtime,''),COALESCE(source_protocol,''),COALESCE(source_container,''),COALESCE(number,''),status,COALESCE(nfo_path,''),COALESCE(output_dir,''),COALESCE(title,''),COALESCE(original_title,''),COALESCE(plot,''),COALESCE(year,0),COALESCE(premiered,''),COALESCE(rating,0),COALESCE(director,''),COALESCE(series,''),COALESCE(maker,''),COALESCE(label,''),COALESCE(collection,''),COALESCE(official_rating,''),COALESCE(sortname,''),COALESCE(taglines,''),COALESCE(provider_id,''),COALESCE(genres,''),COALESCE(tags,''),COALESCE(studios,''),COALESCE(poster_path,''),COALESCE(backdrop_path,''),COALESCE(landscape_path,''),COALESCE(runtime_seconds,0),COALESCE(additional_parts,'[]'),COALESCE(created_at,''),COALESCE(updated_at,''),COALESCE(last_scrape_at,''),COALESCE(last_scrape_error,''),COALESCE(backdrop_paths,'[]'),COALESCE(trailer_url,''),COALESCE(cover_url,''),television,COALESCE(alternate_versions,'[]')"

func (s *Store) Movie(id int64) (Movie, error) {
	row, err := s.db.Query("SELECT "+movieCols+" FROM movies WHERE id=?", id)
	if err != nil {
		return Movie{}, err
	}
	defer row.Close()
	if !row.Next() {
		return Movie{}, sql.ErrNoRows
	}
	return movieScan(row)
}

func (s *Store) SearchFiltered(libraryID int64, term, years, genre string, unplayed bool, sortBy string, desc bool, limit, offset int) ([]Movie, int, error) {
	return s.search(libraryID, term, "", years, genre, "", "", "", "", "", "", unplayed, nil, sortBy, desc, limit, offset)
}

// SearchScoped 供合集上下文检索：collection="*" 限定“属于任一合集”，
// 非空串限定为某个具体合集，空串表示不限合集。
func (s *Store) SearchScoped(libraryID int64, collection, term, years, genre, tags, studios, person string, unplayed bool, favorite *bool, sortBy string, desc bool, limit, offset int, officialRatings ...string) ([]Movie, int, error) {
	return s.SearchScopedContext(context.Background(), libraryID, collection, term, years, genre, tags, studios, person, unplayed, favorite, sortBy, desc, limit, offset, officialRatings...)
}

// SearchScopedContext performs collection-scoped search with cancellation propagated to SQLite.
func (s *Store) SearchScopedContext(ctx context.Context, libraryID int64, collection, term, years, genre, tags, studios, person string, unplayed bool, favorite *bool, sortBy string, desc bool, limit, offset int, officialRatings ...string) ([]Movie, int, error) {
	return s.searchContext(ctx, libraryID, term, "", years, genre, tags, studios, person, collection, "", "", unplayed, favorite, sortBy, desc, limit, offset, officialRatings...)
}

func (s *Store) SearchAll(libraryID int64, term, status, sortBy string, desc bool, limit, offset int) ([]Movie, int, error) {
	return s.search(libraryID, term, status, "", "", "", "", "", "", "", "", false, nil, sortBy, desc, limit, offset)
}

// AdminQuery 管理端列表（媒体墙）的查询条件。
//
// 用结构体而非长参数表：媒体墙的筛选维度会随详情抽屉的实体跳转继续增加，
// 位置参数在调用点极易错位。全部过滤与分页都在 SQL 层完成，
// 避免先分页再过滤导致每页条数与总数失真。
type AdminQuery struct {
	LibraryID  int64 // 0 = 全部媒体库
	MediaType  string
	Term       string // 标题/番号/原名模糊匹配
	Status     string // "" = 可播放+手动录入
	Protocol   string // source_protocol
	Genre      string
	Tag        string
	Studio     string
	Person     string
	Collection string // ""=不限；"*"=任一合集成员；其它=具体合集名
	Favorite   *bool
	// Scrape 按刮削结果筛选：""=不限；"failed"=刮削失败；"confirm"=待人工确认。
	Scrape     string
	SortBy     string
	RandomSeed uint32 // 非零时按固定种子打乱，供媒体墙跨页复用。
	Desc       bool
	Limit      int
	Offset     int
}

// SearchAdmin 供管理端列表使用。
func (s *Store) SearchAdmin(q AdminQuery) ([]Movie, int, error) {
	return s.SearchAdminContext(context.Background(), q)
}

// SearchAdminContext performs the management media-wall query with cancellation propagated to SQLite.
func (s *Store) SearchAdminContext(ctx context.Context, q AdminQuery) ([]Movie, int, error) {
	seed := q.RandomSeed
	if strings.EqualFold(q.SortBy, "random") && seed == 0 {
		seed = 1
	}
	return s.searchExcludingContext(ctx, nil, q.LibraryID, q.Term, q.Status, "", q.Genre, q.Tag, q.Studio, q.Person, q.Collection, q.Protocol, q.Scrape,
		false, q.Favorite, movieOrder{by: q.SortBy, desc: q.Desc, randomSeed: seed, itemTypes: strings.Fields(q.MediaType)}, q.Limit, q.Offset)
}

// MoviesForProbe 返回媒体信息探测的候选影片，只挑有 NFO 的条目：
// 探测结果写回 NFO，没有 NFO 的条目（pending）不在其职责范围内——写入 NFO 会让
// 下次扫库把它误判为 success，破坏「扫描只负责入库」的边界。
//
// 同时取出 additional_parts 和 alternate_versions：分集影片的每个分段、
// 同目录备选版本都有自己的 .strm，调用方要能为每个来源留下独立的探测缓存。
// status 为空表示不限状态；limit<=0 表示不限条数。
func (s *Store) MoviesForProbe(libraryID int64, status string, limit int) ([]Movie, error) {
	query := "SELECT id,library_id,nfo_path,source_path,COALESCE(title,''),COALESCE(additional_parts,'[]'),COALESCE(alternate_versions,'[]') FROM movies WHERE COALESCE(nfo_path,'')<>''"
	args := []any{}
	if libraryID > 0 {
		query += " AND library_id=?"
		args = append(args, libraryID)
	}
	if status != "" {
		query += " AND status=?"
		args = append(args, status)
	}
	query += " ORDER BY id"
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Movie
	for rows.Next() {
		var m Movie
		var parts, versions string
		if err := rows.Scan(&m.ID, &m.LibraryID, &m.NFOPath, &m.SourcePath, &m.Title, &parts, &versions); err != nil {
			return nil, err
		}
		m.AdditionalParts = parseStrings(parts)
		if err := json.Unmarshal([]byte(versions), &m.AlternateVersions); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) search(libraryID int64, term, status, years, genre, tags, studios, person, collection, protocol, scrape string, unplayed bool, favorite *bool, sortBy string, desc bool, limit, offset int, officialRatings ...string) ([]Movie, int, error) {
	return s.searchContext(context.Background(), libraryID, term, status, years, genre, tags, studios, person, collection, protocol, scrape, unplayed, favorite, sortBy, desc, limit, offset, officialRatings...)
}

// searchContext is the context-aware internal search entry point.
func (s *Store) searchContext(ctx context.Context, libraryID int64, term, status, years, genre, tags, studios, person, collection, protocol, scrape string, unplayed bool, favorite *bool, sortBy string, desc bool, limit, offset int, officialRatings ...string) ([]Movie, int, error) {
	return s.searchExcludingContext(ctx, nil, libraryID, term, status, years, genre, tags, studios, person, collection, protocol, scrape, unplayed, favorite, movieOrder{by: sortBy, desc: desc}, limit, offset, officialRatings...)
}

type movieOrder struct {
	by         string
	desc       bool
	randomSeed uint32
	itemTypes  []string
}

func (s *Store) searchExcluding(exclude []int64, libraryID int64, term, status, years, genre, tags, studios, person, collection, protocol, scrape string, unplayed bool, favorite *bool, order movieOrder, limit, offset int, officialRatings ...string) ([]Movie, int, error) {
	return s.searchExcludingContext(context.Background(), exclude, libraryID, term, status, years, genre, tags, studios, person, collection, protocol, scrape, unplayed, favorite, order, limit, offset, officialRatings...)
}

// ftsOnlySearchTerm 判断 term 是否可以用 movies_search_fts 的精确短语 MATCH 单独替代 LIKE。
// term 为搜索关键词；返回 true 的条件：至少 3 个字符（trigram 最小匹配长度）、不含 LIKE 通配符 %/_、
// 且不含非 ASCII 的大小写字母（FTS5 trigram 对这类字符的 case folding 与 SQLite LIKE 不一致，
// 例如 'ÄBC' 用 'äbc' 搜时 FTS 命中而 LIKE 不命中）。中文字符无大小写、ASCII 两者一致。
func ftsOnlySearchTerm(term string) bool {
	if utf8.RuneCountInString(term) < 3 || strings.ContainsAny(term, "%_") {
		return false
	}
	for _, r := range term {
		if r > unicode.MaxASCII && (unicode.IsUpper(r) || unicode.IsLower(r) || unicode.IsTitle(r)) {
			return false
		}
	}
	return true
}

// searchExcludingContext builds and executes a filtered search with context-aware count and rows queries.
// When term is covered by the FTS trigram index (see ftsOnlySearchTerm), the redundant
// title/original_title/number/television LIKE predicates are omitted so SQLite only probes FTS.
func (s *Store) searchExcludingContext(ctx context.Context, exclude []int64, libraryID int64, term, status, years, genre, tags, studios, person, collection, protocol, scrape string, unplayed bool, favorite *bool, order movieOrder, limit, offset int, officialRatings ...string) ([]Movie, int, error) {
	where := []string{}
	args := []any{}
	if libraryID > 0 {
		// A fixed library needs one permission check for the query, rather than
		// testing every matching movie against the full visible-library set.
		where = append(where, "EXISTS (SELECT 1 FROM "+s.userLibrariesSQL()+" WHERE id=?)")
		args = append(args, libraryID)
	} else {
		where = append(where, "library_id IN (SELECT id FROM "+s.userLibrariesSQL()+")")
	}
	if len(order.itemTypes) > 0 {
		movie, episode := false, false
		for _, typ := range order.itemTypes {
			movie = movie || typ == "Movie" || typ == "Video"
			episode = episode || typ == "Episode" || typ == "Video"
		}
		switch {
		case movie && episode:
		case movie:
			where = append(where, "television='null'")
		case episode:
			where = append(where, "television<>'null'")
		default:
			where = append(where, "0=1")
		}
	}
	if len(exclude) > 0 {
		where = append(where, "id NOT IN (SELECT value FROM json_each(?))")
		args = append(args, jsonText(exclude))
	}
	switch status {
	case "":
		// 默认口径：只列「能看的」，pending/incompatible 需要显式筛选。
		where = append(where, "status IN ('success','manual')")
	case StatusAll:
		// 明确要求不限状态（如按刮削失败筛选，那些条目多半还是 pending）。
	case "success", "manual":
		// Keep the visible partial indexes usable for an explicit wall status.
		where = append(where, "status IN ('success','manual')", "status=?")
		args = append(args, status)
	default:
		where = append(where, "status=?")
		args = append(args, status)
	}
	if libraryID > 0 {
		where = append(where, "library_id=?")
		args = append(args, libraryID)
	}
	if collection == "*" {
		where = append(where, "COALESCE(collection,'') <> ''")
	} else if collection != "" {
		where = append(where, "collection=?")
		args = append(args, collection)
	}
	if protocol != "" {
		where = append(where, "source_protocol=?")
		args = append(args, protocol)
	}
	switch scrape {
	case ScrapeFilterFailed:
		// 失败与待确认都记在 last_scrape_error 上，用前缀区分（见 SetScrapeResult 的约定）。
		where = append(where, "COALESCE(last_scrape_error,'') <> '' AND last_scrape_error NOT LIKE ?")
		args = append(args, ScrapeConfirmPrefix+"%")
	case ScrapeFilterConfirm:
		where = append(where, "last_scrape_error LIKE ?")
		args = append(args, ScrapeConfirmPrefix+"%")
	}
	if term != "" {
		if ftsOnlySearchTerm(term) {
			quote := string('"')
			escaped := strings.ReplaceAll(term, quote, quote+quote)
			where = append(where, "movies.id IN (SELECT rowid FROM movies_search_fts WHERE movies_search_fts MATCH ?)")
			args = append(args, quote+escaped+quote)
		} else {
			// 非 ASCII 大小写字母（如 Ä/É）在 FTS5 trigram 与 LIKE 中的折叠规则不同，
			// 含 %/_ 或长度不足 3 的词也无法走 trigram，保留原 LIKE 精确过滤。
			if utf8.RuneCountInString(term) >= 3 && !strings.ContainsAny(term, "%_") {
				quote := string('"')
				escaped := strings.ReplaceAll(term, quote, quote+quote)
				where = append(where, "movies.id IN (SELECT rowid FROM movies_search_fts WHERE movies_search_fts MATCH ?)")
				args = append(args, quote+escaped+quote)
			}
			where = append(where, "(title LIKE ? OR original_title LIKE ? OR number LIKE ? OR (COALESCE(television,'') <> '' AND json_extract(television,'$.title') LIKE ?))")
			q := "%" + term + "%"
			args = append(args, q, q, q, q)
		}
	}
	if years != "" {
		parts := strings.Split(years, ",")
		placeholders := make([]string, 0, len(parts))
		for _, part := range parts {
			part = strings.TrimSpace(part)
			if part != "" {
				placeholders = append(placeholders, "?")
				args = append(args, part)
			}
		}
		if len(placeholders) > 0 {
			where = append(where, "CAST(year AS TEXT) IN ("+strings.Join(placeholders, ",")+")")
		}
	}
	if ratings := splitTerms(strings.Join(officialRatings, "|")); len(ratings) > 0 {
		placeholders := make([]string, 0, len(ratings))
		for _, rating := range ratings {
			placeholders = append(placeholders, "?")
			args = append(args, rating)
		}
		where = append(where, "official_rating IN ("+strings.Join(placeholders, ",")+")")
	}
	for _, filter := range []struct{ kind, value string }{
		{FeatureGenre, genre},
		{FeatureTag, tags},
		{FeatureStudio, studios},
	} {
		kind, value := filter.kind, filter.value
		if value == "" {
			continue
		}
		terms := splitTerms(value)
		if len(terms) == 0 {
			continue
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(terms)), ",")
		where = append(where, "EXISTS (SELECT 1 FROM movie_features mf WHERE mf.movie_id = movies.id AND mf.kind = ? AND mf.value COLLATE NOCASE IN ("+placeholders+"))")
		args = append(args, kind)
		for _, t := range terms {
			args = append(args, strings.ReplaceAll(t, `"`, ""))
		}
	}
	if person != "" {
		terms := splitTerms(person)
		if len(terms) > 0 {
			clauses := make([]string, 0, len(terms))
			for _, t := range terms {
				clauses = append(clauses, "(TRIM(movies.director) LIKE ? OR EXISTS (SELECT 1 FROM movie_actors ma WHERE ma.movie_id=movies.id AND ma.actor_name LIKE ?))")
				args = append(args, t, t)
			}
			where = append(where, "("+strings.Join(clauses, " OR ")+")")
		}
	}
	if unplayed {
		where = append(where, "NOT EXISTS (SELECT 1 FROM userdata WHERE userdata.user_id="+s.userKey()+" AND userdata.movie_id=movies.id AND userdata.played=1)")
	}
	if favorite != nil {
		predicate := "EXISTS (SELECT 1 FROM userdata WHERE userdata.user_id=" + s.userKey() + " AND userdata.movie_id=movies.id AND userdata.is_favorite=1)"
		if !*favorite {
			predicate = "NOT " + predicate
		}
		where = append(where, predicate)
	}
	// status=StatusAll 时可能一条过滤条件都没有（此时 where 为空），
	// 必须整段省掉 WHERE，否则会拼出 "SELECT ... FROM movies WHERE " 的残缺 SQL。
	cond := strings.Join(where, " AND ")
	clause := ""
	if cond != "" {
		clause = " WHERE " + cond
	}
	total, err := s.cachedSearchCountContext(ctx, clause, args, unplayed || favorite != nil)
	if err != nil {
		return nil, 0, err
	}
	allowed := map[string]string{
		"title": "title", "year": "year", "date": "premiered", "sortname": "title",
		"datecreated": "id", "random": "title", "communityrating": "rating",
	}
	sortBy := strings.ToLower(order.by)
	column := allowed[sortBy]
	if column == "" {
		column = "title"
	}
	direction := "ASC"
	if order.desc {
		direction = "DESC"
	}
	orderBy := column + " " + direction + ",id"
	if sortBy == "date" {
		orderBy = "CASE WHEN COALESCE(premiered,'')='' THEN 1 ELSE 0 END," + orderBy
	}
	if sortBy == "random" && order.randomSeed != 0 {
		// A seeded odd multiplier permutes 31-bit IDs. Unlike SQLite random(),
		// the rank is stable across LIMIT/OFFSET requests and response-cache hits.
		// Mask before multiplying to stay within SQLite's signed integer range.
		multiplier := ((uint64(order.randomSeed)*2654435761 + 1013904223) & 0x7fffffff) | 1
		orderBy = "(((movies.id & 2147483647) * ?) & 2147483647),id"
		args = append(args, int64(multiplier))
	}
	args = append(args, limit, offset)
	rows, err := s.db.QueryContext(ctx, "SELECT "+movieCols+" FROM movies"+clause+" ORDER BY "+orderBy+" LIMIT ? OFFSET ?", args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []Movie
	for rows.Next() {
		m, e := movieScan(rows)
		if e != nil {
			return nil, 0, e
		}
		out = append(out, m)
	}
	return out, total, rows.Err()
}
func (s *Store) Data(id int64) (UserData, error) {
	var d UserData
	var played, favorite, likes, hidden int
	err := s.db.QueryRow(`SELECT position_ticks,play_count,played,COALESCE(last_played_at,''),COALESCE(last_stopped_ticks,-1),
		COALESCE(is_favorite,0),COALESCE(likes,0),COALESCE(hide_from_resume,0) FROM userdata WHERE user_id=? AND movie_id=?`, s.UserID(), id).Scan(&d.PositionTicks, &d.PlayCount, &played, &d.LastPlayedAt, &d.StoppedTicks, &favorite, &likes, &hidden)
	d.Played = played != 0
	d.IsFavorite = favorite != 0
	d.Likes = likes
	d.HideFromResume = hidden != 0
	if err == sql.ErrNoRows {
		d, _ = s.overlayPlayback(id, UserData{})
		return d, nil
	}
	d, _ = s.overlayPlayback(id, d)
	return d, err
}

// DataFor 批量读取多部影片的 UserData（一次 IN 查询，替代列表页逐片 Data() 的 N+1）。
func (s *Store) DataFor(ids []int64) (map[int64]UserData, error) {
	out := make(map[int64]UserData, len(ids))
	defer func() { s.overlayPlaybackMap(out, ids) }()
	if len(ids) == 0 {
		return out, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := s.db.Query(`SELECT movie_id,position_ticks,play_count,played,COALESCE(last_played_at,''),COALESCE(last_stopped_ticks,-1),
		COALESCE(is_favorite,0),COALESCE(likes,0),COALESCE(hide_from_resume,0) FROM userdata WHERE user_id=`+s.userKey()+` AND movie_id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var d UserData
		var id int64
		var played, favorite, likes, hidden int
		if err := rows.Scan(&id, &d.PositionTicks, &d.PlayCount, &played, &d.LastPlayedAt, &d.StoppedTicks, &favorite, &likes, &hidden); err != nil {
			return nil, err
		}
		d.Played = played != 0
		d.IsFavorite = favorite != 0
		d.Likes = likes
		d.HideFromResume = hidden != 0
		out[id] = d
	}
	return out, rows.Err()
}

// ActorRef 演员及其头像索引。
//
// AvatarURL 来自 NFO 的 <actor><thumb>（远端地址，真源），AvatarTag 是本地副本
// avatars/<hash>.webp 的内容标识，二者都为空表示该演员尚无头像。
type ActorRef struct {
	Name      string `json:"name"`
	AvatarURL string `json:"avatar_url,omitempty"`
	AvatarTag string `json:"avatar_tag,omitempty"`
}

// ActorsFor 批量读取多部影片的演员列表（一次 IN 查询，替代列表页逐片 Actors() 的 N+1），
// 同时带回头像字段——列表页的 People[] 需要 PrimaryImageTag，逐片回查会退化成 N+1。
func (s *Store) ActorsFor(ids []int64) (map[int64][]ActorRef, error) {
	out := make(map[int64][]ActorRef, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := s.db.Query(`SELECT ma.movie_id, ma.actor_name, COALESCE(a.avatar_url,''), COALESCE(a.avatar_tag,'')
		FROM movie_actors ma LEFT JOIN actors a ON a.name=ma.actor_name
		WHERE ma.movie_id IN (`+placeholders+`) ORDER BY ma.movie_id, ma.actor_name`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var actor ActorRef
		if err := rows.Scan(&id, &actor.Name, &actor.AvatarURL, &actor.AvatarTag); err != nil {
			return nil, err
		}
		out[id] = append(out[id], actor)
	}
	return out, rows.Err()
}

// ActorAvatar 按演员名查头像索引；查无此人时返回零值（不报错）。
func (s *Store) ActorAvatar(name string) (ActorRef, error) {
	var actor ActorRef
	err := s.db.QueryRow("SELECT name, COALESCE(avatar_url,''), COALESCE(avatar_tag,'') FROM actors WHERE name=?",
		strings.TrimSpace(name)).Scan(&actor.Name, &actor.AvatarURL, &actor.AvatarTag)
	if err == sql.ErrNoRows {
		return ActorRef{}, nil
	}
	return actor, err
}

// SetActorAvatar 只更新头像索引（供头像任务写入，不动影片-演员关系）。
// tag 为空表示暂无本地副本，此时保留原有标识不变。
func (s *Store) SetActorAvatar(name, url, tag string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	_, err := s.db.Exec(`INSERT INTO actors(name,avatar_url,avatar_tag,updated_at) VALUES(?,?,?,?)
		ON CONFLICT(name) DO UPDATE SET
			avatar_url=CASE WHEN excluded.avatar_url<>'' THEN excluded.avatar_url ELSE actors.avatar_url END,
			avatar_tag=CASE WHEN excluded.avatar_tag<>'' THEN excluded.avatar_tag ELSE actors.avatar_tag END`,
		name, url, tag, time.Now().UTC().Format(time.RFC3339))
	if err == nil {
		s.actorVersion.Add(1)
	}
	return err
}

// b2i 把布尔值转成 SQLite 的 0/1。
func b2i(v bool) int {
	if v {
		return 1
	}
	return 0
}

// SavePlayback 只写播放相关列。播放上报与各 setter 各写各的列，
// 避免「读整行→改一列→写回整行」时用旧值覆盖并发的收藏/评分变更。
func (s *Store) SavePlayback(id int64, positionTicks, playCount int64, lastPlayedAt string, stoppedTicks int64) error {
	_, err := s.queuePlayback(id, positionTicks, playCount, lastPlayedAt, stoppedTicks)
	return err
}

// SetPlayed 只更新已播标记。
func (s *Store) SetPlayed(id int64, played bool) error {
	if err := s.flushPlaybackBeforeMutation(id); err != nil {
		return err
	}
	_, err := s.db.Exec(`INSERT INTO userdata(user_id,movie_id,played) VALUES(?,?,?)
		ON CONFLICT(user_id,movie_id) DO UPDATE SET played=excluded.played`, s.UserID(), id, b2i(played))
	if err == nil {
		s.touchUserData(id)
		s.touchSearchUserData()
	}
	return err
}

// SetFavorite 收藏/取消收藏。
func (s *Store) SetFavorite(id int64, favorite bool) error {
	_, err := s.db.Exec(`INSERT INTO userdata(user_id,movie_id,is_favorite) VALUES(?,?,?)
		ON CONFLICT(user_id,movie_id) DO UPDATE SET is_favorite=excluded.is_favorite`, s.UserID(), id, b2i(favorite))
	if err == nil {
		s.touchUserData(id)
		s.touchSearchUserData()
	}
	return err
}

// SetLikes 个人评分：1 赞 / -1 踩 / 0 清除。
func (s *Store) SetLikes(id int64, likes int) error {
	_, err := s.db.Exec(`INSERT INTO userdata(user_id,movie_id,likes) VALUES(?,?,?)
		ON CONFLICT(user_id,movie_id) DO UPDATE SET likes=excluded.likes`, s.UserID(), id, likes)
	if err == nil {
		s.touchUserData(id)
	}
	return err
}

// SetHideFromResume 隐藏/恢复续播。
func (s *Store) SetHideFromResume(id int64, hidden bool) error {
	if err := s.flushPlaybackBeforeMutation(id); err != nil {
		return err
	}
	_, err := s.db.Exec(`INSERT INTO userdata(user_id,movie_id,hide_from_resume) VALUES(?,?,?)
		ON CONFLICT(user_id,movie_id) DO UPDATE SET hide_from_resume=excluded.hide_from_resume`, s.UserID(), id, b2i(hidden))
	if err == nil {
		s.touchUserData(id)
	}
	return err
}
func (s *Store) Probe(method, path, query, body string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO api_probe(method,path,query,body_preview,created_at) VALUES(?,?,?,?,?)", method, path, query, body, time.Now().UTC().Format(time.RFC3339)); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err = tx.Exec("DELETE FROM api_probe WHERE id NOT IN (SELECT id FROM api_probe ORDER BY id DESC LIMIT 1000)"); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *Store) ClearProbes() error {
	_, err := s.db.Exec("DELETE FROM api_probe")
	return err
}

// ReplaceActors 覆盖一部影片的演员关系，并把 NFO 带来的头像地址同步进 actors 表。
// 传入 avatar 为空时不清空已有头像——扫库多数时候只读到姓名，
// 不能让一次扫描把头像任务已写入的索引抹掉。
func (s *Store) ReplaceActors(movieID int64, actors []ActorRef) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := replaceActorsTx(tx, movieID, actors); err != nil {
		return err
	}
	if err := refreshFeaturesTx(tx, movieID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.TouchMovie(movieID)
	return nil
}

func replaceActorsTx(transaction *sql.Tx, movieID int64, actors []ActorRef) error {
	if _, err := transaction.Exec("DELETE FROM movie_actors WHERE movie_id=?", movieID); err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	for _, actor := range actors {
		name := strings.TrimSpace(actor.Name)
		if name == "" {
			continue
		}
		if _, err := transaction.Exec(`INSERT INTO actors(name,avatar_url,updated_at) VALUES(?,?,?)
			ON CONFLICT(name) DO UPDATE SET
				avatar_url=CASE WHEN excluded.avatar_url<>'' THEN excluded.avatar_url ELSE actors.avatar_url END,
				updated_at=excluded.updated_at`,
			name, strings.TrimSpace(actor.AvatarURL), now); err != nil {
			return err
		}
		if _, err := transaction.Exec("INSERT OR IGNORE INTO movie_actors(movie_id,actor_name) VALUES(?,?)", movieID, name); err != nil {
			return err
		}
	}
	return nil
}

// Actors 返回一部影片的演员（含头像索引），按姓名排序。
func (s *Store) Actors(movieID int64) ([]ActorRef, error) {
	rows, err := s.db.Query(`SELECT ma.actor_name, COALESCE(a.avatar_url,''), COALESCE(a.avatar_tag,'')
		FROM movie_actors ma LEFT JOIN actors a ON a.name=ma.actor_name
		WHERE ma.movie_id=? ORDER BY ma.actor_name`, movieID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ActorRef
	for rows.Next() {
		var actor ActorRef
		if err := rows.Scan(&actor.Name, &actor.AvatarURL, &actor.AvatarTag); err != nil {
			return nil, err
		}
		out = append(out, actor)
	}
	return out, rows.Err()
}

// Latest 返回库内最近入库的可见影片（按入库倒序）。
func (s *Store) Latest(libraryID int64, limit, offset int, itemTypes ...string) ([]Movie, error) {
	query := "SELECT " + movieCols + " FROM " + s.userMoviesSQL() + " movies WHERE status IN ('success','manual')"
	query += mediaTypeClause(itemTypes)
	args := []any{}
	if libraryID > 0 {
		query += " AND library_id=?"
		args = append(args, libraryID)
	}
	query += " ORDER BY id DESC LIMIT ? OFFSET ?"
	args = append(args, limit, offset)
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Movie
	for rows.Next() {
		m, err := movieScan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Resumed 返回有播放进度、未看完且未隐藏续播的可见媒体（按标题排序，与列表口径一致），
// 供「继续观看」直接分页，避免全量载入后在内存里过滤。
func (s *Store) Resumed(limit, offset int) ([]Movie, int, error) {
	return s.ResumedScoped(0, nil, limit, offset)
}
func (s *Store) ResumedScoped(libraryID int64, itemTypes []string, limit, offset int) ([]Movie, int, error) {
	cond := ` FROM ` + s.userMoviesSQL() + ` movies JOIN ` + s.userDataSQL() + ` u ON u.movie_id=movies.id
		WHERE movies.status IN ('success','manual') AND u.position_ticks>0 AND COALESCE(u.played,0)=0 AND COALESCE(u.hide_from_resume,0)=0`
	cond += mediaTypeClause(itemTypes)
	args := []any{}
	if libraryID > 0 {
		cond += " AND movies.library_id=?"
		args = append(args, libraryID)
	}
	var total int
	if err := s.db.QueryRow("SELECT COUNT(*)"+cond, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, limit, offset)
	rows, err := s.db.Query("SELECT "+movieCols+cond+" ORDER BY movies.title, movies.id LIMIT ? OFFSET ?", args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []Movie
	for rows.Next() {
		m, err := movieScan(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, m)
	}
	return out, total, rows.Err()
}

// CountByStatus 统计某状态的影片数（管理端总览用，避免为计数拉回整批影片）。
func (s *Store) CountByStatus(status string) (int, error) {
	var count int
	err := s.db.QueryRow("SELECT COUNT(*) FROM movies WHERE status=?", status).Scan(&count)
	return count, err
}

func (s *Store) Probes(limit int) ([]map[string]any, error) {
	rows, err := s.db.Query("SELECT id,method,path,query,body_preview,created_at FROM api_probe ORDER BY id DESC LIMIT ?", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var id int64
		var method, path, query, body, created string
		if err := rows.Scan(&id, &method, &path, &query, &body, &created); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"id": id, "method": method, "path": path, "query": query, "body": body, "created_at": created})
	}
	return out, rows.Err()
}
func NotFound(err error) bool   { return err == sql.ErrNoRows }
func (m Movie) IsVisible() bool { return m.Status == "success" || m.Status == "manual" }

// splitTerms 把查询参数拆成去空白的项。Emby 的 Genres/Tags/Studios 形如 "a|b"，
// GenreIds/PersonIds 等形如 "a,b"；这里两种分隔符都接受。
func splitTerms(value string) []string {
	var out []string
	for _, p := range strings.Split(strings.ReplaceAll(value, "|", ","), ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// featuresBackfillDone 非阻塞地判断存量影片的倒排特征回填是否已结束。
// featuresReady 为 nil（未走 Open 初始化的实例）或未关闭时返回 false，调用方应回退到原表扫描。
func (s *Store) featuresBackfillDone() bool {
	if s.featuresReady == nil {
		return false
	}
	select {
	case <-s.featuresReady:
		return true
	default:
		return false
	}
}

// distinctStrings 对可见影片某 JSON 列（genres/tags/studios）做去重。
// 特征回填完成后改走 movie_features 倒排表（按 kind 走索引并 JOIN 用户可见影片），
// 避免解析每部影片的 JSON 数组；回填未完成时回退原 JSON 扫描以保证结果完整。
// collection："" 不限；"*" 限定“属于任一合集”；其它值限定具体合集。
// 返回去重后的名称切片（按值排序）或查询错误。
func (s *Store) distinctStrings(libraryID int64, collection, column string) ([]string, error) {
	if kind, ok := map[string]string{"genres": FeatureGenre, "tags": FeatureTag, "studios": FeatureStudio}[column]; ok && s.featuresBackfillDone() {
		query := `SELECT DISTINCT mf.value FROM movie_features mf
			JOIN ` + s.userMoviesSQL() + ` movies ON movies.id=mf.movie_id
			WHERE mf.kind=? AND movies.status IN ('success','manual')`
		args := []any{kind}
		if libraryID > 0 {
			query += " AND movies.library_id=?"
			args = append(args, libraryID)
		}
		if collection == "*" {
			query += " AND COALESCE(movies.collection,'') <> ''"
		} else if collection != "" {
			query += " AND movies.collection=?"
			args = append(args, collection)
		}
		query += " ORDER BY mf.value"
		rows, err := s.db.Query(query, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := make([]string, 0)
		for rows.Next() {
			var value string
			if err := rows.Scan(&value); err != nil {
				return nil, err
			}
			if value != "" {
				out = append(out, value)
			}
		}
		return out, rows.Err()
	}
	query := "SELECT " + column + " FROM " + s.userMoviesSQL() + " movies WHERE status IN ('success','manual')"
	args := []any{}
	if libraryID > 0 {
		query += " AND library_id=?"
		args = append(args, libraryID)
	}
	if collection == "*" {
		query += " AND COALESCE(collection,'') <> ''"
	} else if collection != "" {
		query += " AND collection=?"
		args = append(args, collection)
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := make(map[string]struct{})
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		for _, v := range parseStrings(raw) {
			if v = strings.TrimSpace(v); v != "" {
				seen[v] = struct{}{}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	return out, nil
}

// Genres 返回可见影片的流派名集合（可按媒体库/合集范围过滤）。
func (s *Store) Genres(libraryID int64, collection string) ([]string, error) {
	return s.distinctStrings(libraryID, collection, "genres")
}

// Tags 返回可见影片的标签名集合（可按媒体库/合集范围过滤）。
func (s *Store) Tags(libraryID int64, collection string) ([]string, error) {
	return s.distinctStrings(libraryID, collection, "tags")
}

// Studios 返回可见影片的制片商集合（可按媒体库/合集范围过滤）。
func (s *Store) Studios(libraryID int64, collection string) ([]string, error) {
	return s.distinctStrings(libraryID, collection, "studios")
}

// Persons includes the actor and director identities emitted in People DTOs.
func (s *Store) Persons(libraryID int64, collection string) ([]string, error) {
	query := `WITH people AS (
		SELECT movie_id, actor_name AS name FROM movie_actors
		UNION SELECT id, TRIM(director) FROM movies WHERE TRIM(COALESCE(director,''))<>''
	) SELECT DISTINCT people.name FROM people
		JOIN ` + s.userMoviesSQL() + ` movies ON movies.id=people.movie_id
		WHERE movies.status IN ('success','manual')`
	args := []any{}
	if libraryID > 0 {
		query += " AND movies.library_id=?"
		args = append(args, libraryID)
	}
	if collection == "*" {
		query += " AND COALESCE(movies.collection,'') <> ''"
	} else if collection != "" {
		query += " AND movies.collection=?"
		args = append(args, collection)
	}
	query += " ORDER BY people.name"
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// Collections 返回可见影片去重后的合集名（来自 NFO <set><name>）。
// minMovies 是合集的最低影片数：低于它的合集不生成（只有一部影片的合集
// 在客户端里只是一个多余的文件夹）。传 0 或负数视为 1（不过滤）。
func (s *Store) Collections(minMovies int) ([]string, error) {
	if minMovies < 1 {
		minMovies = 1
	}
	rows, err := s.db.Query(`SELECT collection FROM `+s.userMoviesSQL()+`
		WHERE status IN ('success','manual') AND COALESCE(collection,'') <> ''
		GROUP BY collection HAVING COUNT(*) >= ?
		ORDER BY collection`, minMovies)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// entityColumns 实体类型 → movies 上存实体的 JSON 列。
var entityColumns = map[string]string{
	"Genre":  "genres",
	"Tag":    "tags",
	"Studio": "studios",
}

// EntityPoster returns a representative stored poster or source reference for
// request-time artwork discovery. collection limits the scope (""/"*"/name).
// For Genre/Tag/Studio it looks up movie_features via the case-insensitive index
// once feature backfill is complete (preserving user-library, status and collection
// filtering and ORDER BY id DESC fallback); otherwise or for Person it keeps the
// original relation/JSON LIKE query. A missing poster returns ("", nil).
func (s *Store) EntityPoster(kind, name string, libraryID int64, collection string) (string, error) {
	from := s.userMoviesSQL() + " movies"
	if kind == "Person" {
		from = "movie_actors ma JOIN " + s.userMoviesSQL() + " movies ON movies.id=ma.movie_id"
	}
	query := `SELECT COALESCE(NULLIF(poster_path,''),source_path) FROM ` + from + `
		WHERE movies.status IN ('success','manual')`
	args := []any{}
	if libraryID > 0 {
		query += " AND movies.library_id=?"
		args = append(args, libraryID)
	}
	if collection == "*" {
		query += " AND COALESCE(movies.collection,'') <> ''"
	} else if collection != "" {
		query += " AND movies.collection=?"
		args = append(args, collection)
	}
	if kind == "Person" {
		query += " AND ma.actor_name=?"
		args = append(args, name)
	} else {
		column, ok := entityColumns[kind]
		if !ok {
			return "", nil
		}
		featureKinds := map[string]string{"Genre": FeatureGenre, "Tag": FeatureTag, "Studio": FeatureStudio}
		if featureKind, known := featureKinds[kind]; known && s.featuresBackfillDone() {
			// LIKE '%"name"%' 对 JSON 元素做 ASCII 大小写不敏感的精确匹配，
			// 对应倒排表中 kind 相等且 value COLLATE NOCASE 相等。
			query += " AND movies.id IN (SELECT movie_id FROM movie_features WHERE kind=? AND value COLLATE NOCASE=?)"
			args = append(args, featureKind, name)
		} else {
			query += " AND " + column + " LIKE ?"
			args = append(args, "%\""+strings.ReplaceAll(name, `"`, "")+"\"%")
		}
	}
	query += " ORDER BY movies.id DESC LIMIT 1"
	var path string
	err := s.db.QueryRow(query, args...).Scan(&path)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return path, err
}

// RepresentativeArt 返回媒体库“主视觉”路径：优先取最近入库且带 fanart 的宽图，
// 无宽图则回退 poster。对应 4.9 媒体库 auto_poster 用宽图当封面的观感。
func (s *Store) RepresentativeArt(libraryID int64) (string, error) {
	var path string
	err := s.db.QueryRow(`SELECT backdrop_path FROM movies
		WHERE library_id=? AND status IN ('success','manual') AND backdrop_path<>''
		ORDER BY id DESC LIMIT 1`, libraryID).Scan(&path)
	if err == nil {
		return path, nil
	}
	if err != sql.ErrNoRows {
		return "", err
	}
	err = s.db.QueryRow(`SELECT poster_path FROM movies
		WHERE library_id=? AND status IN ('success','manual') AND poster_path<>''
		ORDER BY id DESC LIMIT 1`, libraryID).Scan(&path)
	if err == sql.ErrNoRows {
		err = s.db.QueryRow(`SELECT source_path FROM movies WHERE library_id=? AND status IN ('success','manual') ORDER BY id DESC LIMIT 1`, libraryID).Scan(&path)
		if err == sql.ErrNoRows {
			return "", nil
		}
	}
	return path, err
}

// CollectionPoster returns a stored poster or source reference for lazy artwork.
func (s *Store) CollectionPoster(collection string) (string, error) {
	var path string
	err := s.db.QueryRow(`SELECT COALESCE(NULLIF(poster_path,''),source_path) FROM `+s.userMoviesSQL()+`
		WHERE collection=? AND status IN ('success','manual')
		ORDER BY id DESC LIMIT 1`, collection).Scan(&path)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return path, err
}

// CollectionStat 合集的聚合信息：影片数、代表海报、去重流派。
type CollectionStat struct {
	Count  int
	Poster string
	Genres []string
}

// CollectionStats 批量返回各合集的聚合信息，供合集列表一次取回，
// 避免逐项调 CollectionSummary/CollectionPoster 造成的 N+1 查询。
// minMovies 与 Collections 同义：低于该影片数的合集不返回。
func (s *Store) CollectionStats(minMovies int) (map[string]CollectionStat, error) {
	return s.LibraryCollectionStats(0, minMovies)
}

// LibraryCollectionStats scopes membership, counts and genres before aggregation.
func (s *Store) LibraryCollectionStats(libraryID int64, minMovies int) (map[string]CollectionStat, error) {
	movies := s.userMoviesSQL()
	if libraryID > 0 {
		movies = "(SELECT * FROM " + movies + " WHERE library_id=" + strconv.FormatInt(libraryID, 10) + ")"
	}
	if minMovies < 1 {
		minMovies = 1
	}
	rows, err := s.db.Query(`SELECT m1.collection, COUNT(*),
		COALESCE((SELECT COALESCE(NULLIF(m2.poster_path,''),m2.source_path) FROM `+movies+` m2
			WHERE m2.collection=m1.collection AND m2.status IN ('success','manual')
			ORDER BY m2.id DESC LIMIT 1),'')
		FROM `+movies+` m1
		WHERE m1.status IN ('success','manual') AND COALESCE(m1.collection,'')<>''
		GROUP BY m1.collection HAVING COUNT(*) >= ?`, minMovies)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]CollectionStat)
	for rows.Next() {
		var name, poster string
		var count int
		if err := rows.Scan(&name, &count, &poster); err != nil {
			return nil, err
		}
		out[name] = CollectionStat{Count: count, Poster: poster}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 流派存在每行的 JSON 列里，单独取两列后在内存聚合去重。
	rows2, err := s.db.Query(`SELECT collection, COALESCE(genres,'') FROM ` + movies + `
		WHERE status IN ('success','manual') AND COALESCE(collection,'')<>''`)
	if err != nil {
		return nil, err
	}
	defer rows2.Close()
	genres := make(map[string]map[string]struct{})
	for rows2.Next() {
		var name, raw string
		if err := rows2.Scan(&name, &raw); err != nil {
			return nil, err
		}
		for _, g := range parseStrings(raw) {
			if g = strings.TrimSpace(g); g != "" {
				if genres[name] == nil {
					genres[name] = make(map[string]struct{})
				}
				genres[name][g] = struct{}{}
			}
		}
	}
	if err := rows2.Err(); err != nil {
		return nil, err
	}
	for name, set := range genres {
		stat, ok := out[name]
		if !ok {
			// 影片数不足最低阈值的合集已被上面的 HAVING 过滤掉，
			// 这里不能再以零值补回 map（否则列表里会冒出 Count=0 的合集）。
			continue
		}
		for g := range set {
			stat.Genres = append(stat.Genres, g)
		}
		out[name] = stat
	}
	return out, nil
}

// CollectionSummary 返回合集内可见影片数与该合集聚合出的流派（去重）。
func (s *Store) CollectionSummary(collection string) (count int, genres []string, err error) {
	if err = s.db.QueryRow(`SELECT COUNT(*) FROM `+s.userMoviesSQL()+`
		WHERE collection=? AND status IN ('success','manual')`, collection).Scan(&count); err != nil {
		return 0, nil, err
	}
	rows, err := s.db.Query(`SELECT COALESCE(genres,'') FROM `+s.userMoviesSQL()+`
		WHERE collection=? AND status IN ('success','manual')`, collection)
	if err != nil {
		return count, nil, err
	}
	defer rows.Close()
	seen := make(map[string]struct{})
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return count, nil, err
		}
		for _, g := range parseStrings(raw) {
			if g = strings.TrimSpace(g); g != "" {
				seen[g] = struct{}{}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return count, nil, err
	}
	for g := range seen {
		genres = append(genres, g)
	}
	return count, genres, nil
}

// UnplayedInLibrary 统计库内可见且未标记已播的影片数。
func (s *Store) UnplayedInLibrary(libraryID int64) (int, error) {
	var count int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM movies WHERE library_id=? AND status IN ('success','manual')
		AND NOT EXISTS (SELECT 1 FROM userdata u WHERE u.user_id=`+s.userKey()+` AND u.movie_id=movies.id AND u.played=1)`, libraryID).Scan(&count)
	return count, err
}

// —— 计划任务（cron）：定义存 DB，执行历史不落库，只保留「上次结果」 ——

// ScheduledTask 一条计划任务定义。
//
// Params 为任务参数（JSON 文本，缺省 "{}"），具体字段由任务类型决定；
// 用单列存 JSON 是为了新增任务类型时不必改表。
type ScheduledTask struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Cron        string `json:"cron"`
	Params      string `json:"params"`
	Enabled     bool   `json:"enabled"`
	LastRunAt   string `json:"last_run_at,omitempty"`
	LastStatus  string `json:"last_status,omitempty"`  // success / failed / skipped / cancelled
	LastMessage string `json:"last_message,omitempty"` // 失败、跳过或取消原因
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

const scheduledColumns = "id,name,type,cron,params,enabled,last_run_at,last_status,last_message,created_at,updated_at"

func scanScheduled(row interface{ Scan(...any) error }) (ScheduledTask, error) {
	var v ScheduledTask
	var lastRun, lastStatus, lastMessage sql.NullString
	err := row.Scan(&v.ID, &v.Name, &v.Type, &v.Cron, &v.Params, &v.Enabled,
		&lastRun, &lastStatus, &lastMessage, &v.CreatedAt, &v.UpdatedAt)
	v.LastRunAt, v.LastStatus, v.LastMessage = lastRun.String, lastStatus.String, lastMessage.String
	return v, err
}

// ScheduledTasks 返回全部计划任务（含已禁用），按 id 排序。
func (s *Store) ScheduledTasks() ([]ScheduledTask, error) {
	rows, err := s.db.Query("SELECT " + scheduledColumns + " FROM scheduled_tasks ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScheduledTask
	for rows.Next() {
		v, err := scanScheduled(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// ScheduledTask 按 id 返回单条计划任务。
func (s *Store) ScheduledTask(id int64) (ScheduledTask, error) {
	return scanScheduled(s.db.QueryRow("SELECT "+scheduledColumns+" FROM scheduled_tasks WHERE id=?", id))
}

// CreateScheduledTask 新建计划任务并返回落库后的完整记录。
func (s *Store) CreateScheduledTask(v ScheduledTask) (ScheduledTask, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	if v.Params == "" {
		v.Params = "{}"
	}
	result, err := s.db.Exec(`INSERT INTO scheduled_tasks(name,type,cron,params,enabled,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?)`, v.Name, v.Type, v.Cron, v.Params, v.Enabled, now, now)
	if err != nil {
		return ScheduledTask{}, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return ScheduledTask{}, err
	}
	return s.ScheduledTask(id)
}

// UpdateScheduledTask 覆盖计划任务的可编辑字段（保留上次执行结果）。
func (s *Store) UpdateScheduledTask(v ScheduledTask) (ScheduledTask, error) {
	if v.Params == "" {
		v.Params = "{}"
	}
	result, err := s.db.Exec(`UPDATE scheduled_tasks SET name=?,type=?,cron=?,params=?,enabled=?,updated_at=? WHERE id=?`,
		v.Name, v.Type, v.Cron, v.Params, v.Enabled, time.Now().UTC().Format(time.RFC3339), v.ID)
	if err != nil {
		return ScheduledTask{}, err
	}
	if count, err := result.RowsAffected(); err != nil {
		return ScheduledTask{}, err
	} else if count == 0 {
		return ScheduledTask{}, sql.ErrNoRows
	}
	return s.ScheduledTask(v.ID)
}

// SetScheduledTaskEnabled 只切换启用状态（列表页开关用，避免整体覆盖）。
func (s *Store) SetScheduledTaskEnabled(id int64, enabled bool) error {
	result, err := s.db.Exec(`UPDATE scheduled_tasks SET enabled=?,updated_at=? WHERE id=?`,
		enabled, time.Now().UTC().Format(time.RFC3339), id)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil {
		return err
	} else if count == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *Store) DeleteScheduledTask(id int64) error {
	result, err := s.db.Exec("DELETE FROM scheduled_tasks WHERE id=?", id)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil {
		return err
	} else if count == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// RecordScheduledResult 记录一次执行的结束状态（status: success/failed/skipped）。
func (s *Store) RecordScheduledResult(id int64, status, message string) error {
	_, err := s.db.Exec(`UPDATE scheduled_tasks SET last_run_at=?,last_status=?,last_message=? WHERE id=?`,
		time.Now().UTC().Format(time.RFC3339), status, message, id)
	return err
}

// —— 设置项（刮削器等运行期配置）：只存已改过的键，缺省值由代码兜底 ——

// —— 刮削（R4）：目标选取、结果记录、头像任务候选 ——

// StatusAll 是「不限状态」的哨兵值：search 的默认口径只列 success/manual，
// 需要看到 pending（刮削失败/待确认的条目）时必须显式传它，而不是传空串。
const StatusAll = "__all__"

// 刮削结果的筛选值（AdminQuery.Scrape）。
const (
	ScrapeFilterFailed  = "failed"
	ScrapeFilterConfirm = "confirm"
)

// ScrapeConfirmPrefix 批量刮削「非番号精确命中」的待人工确认标记前缀。
// 与真实失败共用 last_scrape_error 一列（需求 5f：不新增 status 枚举），
// 靠这个前缀把「需要人工介入」与「任务出错」区分开。
const ScrapeConfirmPrefix = "[待人工确认] "

// MoviesForScrape 返回刮削候选影片。
//
//   - libraryID=0 表示全部媒体库；
//   - onlyMissing=true 只挑元数据缺失的（无 NFO 或无标题），这是默认范围；
//   - 永远排除 incompatible——它们的源不是 http(s)，
//     写 NFO 也改变不了可播放性（判定只看 .strm 内容）。
//
// 顺带取出 additional_parts 与 nfo_path：刮削只写主 NFO，分段不单独处理。
func (s *Store) MoviesForScrape(libraryID int64, onlyMissing bool, limit int) ([]Movie, error) {
	if libraryID > 0 {
		if err := s.RequireDirectory(libraryID); err != nil {
			return nil, err
		}
	}
	query := "SELECT " + movieCols + " FROM movies WHERE status <> 'incompatible' AND television='null' AND library_id IN (SELECT id FROM libraries WHERE source_type='nfo_directory' AND type<>'tvshows')"
	args := []any{}
	if libraryID > 0 {
		query += " AND library_id=?"
		args = append(args, libraryID)
	}
	if onlyMissing {
		query += " AND (COALESCE(nfo_path,'')='' OR COALESCE(title,'')='')"
	}
	query += " ORDER BY id"
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Movie
	for rows.Next() {
		m, err := movieScan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// CountMoviesForScrape 统计候选数量，供管理端展示「本次会处理多少条」。
func (s *Store) CountMoviesForScrape(libraryID int64, onlyMissing bool) (int, error) {
	if libraryID > 0 {
		if err := s.RequireDirectory(libraryID); err != nil {
			return 0, err
		}
	}
	query := "SELECT COUNT(*) FROM movies WHERE status <> 'incompatible' AND television='null' AND library_id IN (SELECT id FROM libraries WHERE source_type='nfo_directory' AND type<>'tvshows')"
	args := []any{}
	if libraryID > 0 {
		query += " AND library_id=?"
		args = append(args, libraryID)
	}
	if onlyMissing {
		query += " AND (COALESCE(nfo_path,'')='' OR COALESCE(title,'')='')"
	}
	var count int
	err := s.db.QueryRow(query, args...).Scan(&count)
	return count, err
}

// SetScrapeResult 记录一次刮削的结束状态。message 为空表示成功（清空上次的错误）。
func (s *Store) SetScrapeResult(movieID int64, message string) error {
	var libraryID int64
	err := s.db.QueryRow("UPDATE movies SET last_scrape_at=?,last_scrape_error=? WHERE id=? RETURNING library_id", time.Now().UTC().Format(time.RFC3339), message, movieID).Scan(&libraryID)
	if err == sql.ErrNoRows {
		return nil
	}
	if err == nil {
		s.TouchMovie(movieID)
		s.scrapeVersion.Add(1)
		v, _ := s.scrapeVersions.LoadOrStore(libraryID, &atomic.Uint64{})
		v.(*atomic.Uint64).Add(1)
	}
	return err
}

// ActorsMissingAvatar 返回还没有头像的演员名（供 scrape_avatars 任务）。
//
// 只挑至少参演过一部可见影片的演员：演员表里可能有历史遗留的孤立名字，
// 没有对应影片就没有写 NFO 头像真源的地方，处理了也留不住。
// libraryID>0 时只统计该库内的演员。
func (s *Store) ActorsMissingAvatar(libraryID int64, limit int) ([]string, error) {
	return s.actorNames(libraryID, limit, true)
}

// ActorNames includes actors with remote URLs: a local portrait or pending repair may still be missing.
func (s *Store) ActorNames(libraryID int64) ([]string, error) {
	return s.actorNames(libraryID, 0, false)
}
func (s *Store) actorNames(libraryID int64, limit int, missing bool) ([]string, error) {
	query := `SELECT DISTINCT a.name FROM actors a
		JOIN movie_actors ma ON ma.actor_name = a.name
		JOIN movies m ON m.id = ma.movie_id
		WHERE m.status IN ('success','manual')`
	if missing {
		query += " AND COALESCE(a.avatar_url,'')=''"
	}
	args := []any{}
	if libraryID > 0 {
		query += " AND m.library_id=?"
		args = append(args, libraryID)
	}
	query += " ORDER BY a.name"
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// MoviesByActor 返回某演员参演的可见影片（头像任务要逐个改写它们的 NFO）。
func (s *Store) MoviesByActor(name string) ([]Movie, error) {
	rows, err := s.db.Query("SELECT "+movieCols+` FROM movies
		WHERE status IN ('success','manual')
		  AND EXISTS (SELECT 1 FROM movie_actors ma WHERE ma.movie_id=movies.id AND ma.actor_name=?)
		ORDER BY id`, strings.TrimSpace(name))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Movie
	for rows.Next() {
		m, err := movieScan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
