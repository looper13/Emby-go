package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"
)

const (
	// authPositiveTTL 是已验证凭据的缓存存活时间；正常撤销由 credentialRevision 即时失效，
	// 该 TTL 仅兜底直接改库等绕过 Store 方法的场景。
	authPositiveTTL = 15 * time.Second
	// authNegativeTTL 是未识别凭据的短缓存，避免恶意请求每次打库做哈希比对。
	authNegativeTTL = 3 * time.Second
	// accessPolicyTTL 是库授权结果的兜底存活时间；正常策略写入会递增 accessRevision 立即失效。
	accessPolicyTTL = 5 * time.Second
	// authCacheMaxEntries 是凭据缓存的硬容量上限，防止大量随机无效凭据撑爆内存。
	authCacheMaxEntries = 4096
)

// authCacheEntry 缓存一次凭据解析结果。ok 为 false 表示凭据无效，避免重复打库。
type authCacheEntry struct {
	user      User
	ok        bool
	revision  uint64
	expiresAt time.Time
}

// accessPolicyCacheEntry 缓存一个用户的库访问集合快照。all 为真时访问所有启用库。
type accessPolicyCacheEntry struct {
	all       bool
	libraries map[int64]bool
	revision  uint64
	loadedAt  time.Time
}

// authCache 按凭据摘要缓存用户解析结果；过期或 credentialRevision 变化时重新查库。
// authCacheGet 查询凭据摘要对应的缓存用户。
// token 为原始凭据；返回用户对象、凭据是否有效及本次是否命中未过期且版本一致的缓存。
func (s *Store) authCacheGet(token string) (User, bool, bool) {
	key := credentialDigest(token)
	s.authMu.Lock()
	defer s.authMu.Unlock()
	entry, ok := s.authEntries[key]
	if !ok || entry.revision != s.credentialRevision.Load() || time.Now().After(entry.expiresAt) {
		return User{}, false, false
	}
	return entry.user, entry.ok, true
}

// authCachePut 写入凭据缓存条目。仅在 credentialRevision 与查库前捕获的 revision 一致时写入，
// 防止并发撤销/改密/禁用后把旧结果重新写入新版本缓存；同时保证缓存条目不超过硬上限。
func (s *Store) authCachePut(token string, user User, ok bool, revision uint64) {
	ttl := authPositiveTTL
	if !ok {
		ttl = authNegativeTTL
	}
	now := time.Now()
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if s.credentialRevision.Load() != revision {
		return
	}
	if s.authEntries == nil {
		s.authEntries = make(map[string]authCacheEntry)
	}
	if len(s.authEntries) >= authCacheMaxEntries {
		for k, entry := range s.authEntries {
			if now.After(entry.expiresAt) || entry.revision != revision {
				delete(s.authEntries, k)
			}
		}
		for k := range s.authEntries {
			if len(s.authEntries) < authCacheMaxEntries {
				break
			}
			delete(s.authEntries, k)
		}
	}
	s.authEntries[credentialDigest(token)] = authCacheEntry{
		user:      user,
		ok:        ok,
		revision:  revision,
		expiresAt: now.Add(ttl),
	}
}

// credentialDigest 计算凭据的 SHA-256 摘要作为缓存键，避免明文令牌驻留在缓存键字符串中。
// token 为原始凭据，返回 16 进制摘要字符串。
func credentialDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// bumpCredentialRevision 在所有令牌、API key、用户启停或密码变更后调用，
// 使旧凭据缓存与单管理员缓存立即失效，同时清除库授权缓存。
func (s *Store) bumpCredentialRevision() {
	s.credentialRevision.Add(1)
	s.accessRevision.Add(1)
	s.authMu.Lock()
	s.authEntries = make(map[string]authCacheEntry)
	s.adminUser = User{}
	s.adminUserValid = false
	s.authMu.Unlock()
	s.accessPolicyMu.Lock()
	s.accessPolicies = make(map[int64]accessPolicyCacheEntry)
	s.accessPolicyMu.Unlock()
}

// AuthenticateCredential 用一条查询或缓存命中解析 X-Emby-Token（会话令牌或 API key）。
// 返回的用户保证未禁用。错误为 nil 且 ok=false 表示凭据无效。
func (s *Store) AuthenticateCredential(token string) (User, bool, error) {
	if token == "" {
		return User{}, false, nil
	}
	if user, ok, hit := s.authCacheGet(token); hit {
		return user, ok, nil
	}
	// 在查库前捕获凭据版本，避免并发撤销期间把旧凭据写回新版本缓存。
	revision := s.credentialRevision.Load()
	user, err := s.TokenUser(token)
	if err == nil && !user.Disabled {
		s.authCachePut(token, user, true, revision)
		return user, true, nil
	}
	if err != nil && !isNoRows(err) {
		// 数据库异常不写入负缓存，防止临时抖动把正常用户挡在门外。
		return User{}, false, err
	}
	hasKey, err := s.HasAPIKey(token)
	if err != nil {
		return User{}, false, err
	}
	if hasKey {
		user, err = s.adminUserCached()
		if err != nil || user.Disabled {
			s.authCachePut(token, User{}, false, revision)
			return User{}, false, err
		}
		s.authCachePut(token, user, true, revision)
		return user, true, nil
	}
	s.authCachePut(token, User{}, false, revision)
	return User{}, false, nil
}

// isNoRows 判断数据库错误是否为 sql.ErrNoRows（兼容包装错误）。
// err 为待判断的错误，未命中单行结果时返回 true。
func isNoRows(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}

// adminUserCached 返回用户 1（API key 对应的属主），带缓存以避免每次 API key 鉴权额外查一次 users。
// 查库前捕获 credentialRevision，防止并发改密/禁用期间写回旧的用户记录。
func (s *Store) adminUserCached() (User, error) {
	revision := s.credentialRevision.Load()
	s.authMu.Lock()
	cached, valid := s.adminUser, s.adminUserValid
	s.authMu.Unlock()
	if valid {
		return cached, nil
	}
	user, err := s.User(1)
	if err != nil {
		return User{}, err
	}
	s.authMu.Lock()
	if s.credentialRevision.Load() == revision {
		s.adminUser, s.adminUserValid = user, true
	}
	s.authMu.Unlock()
	return user, nil
}

// accessPolicySnapshot 读取当前用户的库授权快照（按 accessRevision + 短 TTL 缓存）。
func (s *Store) accessPolicySnapshot() (accessPolicyCacheEntry, error) {
	uid := s.UserID()
	revision := s.accessRevision.Load()
	s.accessPolicyMu.Lock()
	if entry, ok := s.accessPolicies[uid]; ok && entry.revision == revision && time.Since(entry.loadedAt) < accessPolicyTTL {
		s.accessPolicyMu.Unlock()
		return entry, nil
	}
	s.accessPolicyMu.Unlock()

	policy, err := s.LibraryAccessPolicy()
	if err != nil {
		if !isNoRows(err) {
			return accessPolicyCacheEntry{}, err
		}
		// user_policy 缺行时与 userLibrariesSQL 的子查询语义一致：视为未开启全库授权，仅看授权表。
		policy = LibraryAccessPolicy{EnableAllFolders: false}
		rows, qerr := s.db.Query("SELECT library_id FROM user_library_grants WHERE user_id=?", uid)
		if qerr != nil {
			return accessPolicyCacheEntry{}, qerr
		}
		for rows.Next() {
			var id int64
			if serr := rows.Scan(&id); serr != nil {
				rows.Close()
				return accessPolicyCacheEntry{}, serr
			}
			policy.LibraryIDs = append(policy.LibraryIDs, id)
		}
		if rerr := rows.Err(); rerr != nil {
			rows.Close()
			return accessPolicyCacheEntry{}, rerr
		}
		rows.Close()
	}
	entry := accessPolicyCacheEntry{
		all:      policy.EnableAllFolders,
		revision: revision,
		loadedAt: time.Now(),
	}
	if !policy.EnableAllFolders {
		entry.libraries = make(map[int64]bool, len(policy.LibraryIDs))
		for _, id := range policy.LibraryIDs {
			entry.libraries[id] = true
		}
	}

	s.accessPolicyMu.Lock()
	if s.accessPolicies == nil {
		s.accessPolicies = make(map[int64]accessPolicyCacheEntry)
	}
	// 复查 revision：并发写策略时不覆盖更新的结果。
	if s.accessRevision.Load() == revision {
		s.accessPolicies[uid] = entry
	}
	s.accessPolicyMu.Unlock()
	return entry, nil
}

// MovieLibraryID 轻量查询影片所属库 id；不存在时返回 ok=false。
// 结果缓存在 movieLibraries（负数表示不存在），避免每次权限校验读整行影片 JSON。
func (s *Store) MovieLibraryID(id int64) (int64, bool) {
	if v, ok := s.movieLibraries.Load(id); ok {
		lib := v.(int64)
		return lib, lib > 0
	}
	var lib int64
	err := s.db.QueryRow("SELECT library_id FROM movies WHERE id=?", id).Scan(&lib)
	if err != nil {
		return 0, false
	}
	actual, _ := s.movieLibraries.LoadOrStore(id, lib)
	actualLib := actual.(int64)
	return actualLib, actualLib > 0
}

// CanAccessLibraryCached 与 CanAccessLibrary 语义一致。
// EnableAllFolders 用户走 libraries 主键轻量 EXISTS 查询（避免嵌套子查询视图且对 enabled 外部变更即时生效）；
// 限定库用户走 accessRevision + 短 TTL 保护的授权快照（授权策略变更时 accessRevision 递增立即失效）。
func (s *Store) CanAccessLibraryCached(id int64) bool {
	policy, err := s.accessPolicySnapshot()
	if err != nil {
		return false
	}
	if !policy.all && !policy.libraries[id] {
		return false
	}
	// 无论全库授权还是限定库授权，原 userLibrariesSQL 都带 enabled=1 条件：
	// 用主键 EXISTS 轻量确认库当前处于启用状态，外部 SQL 停用库时立即生效。
	var enabled bool
	err = s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM libraries WHERE id=? AND enabled=1)", id).Scan(&enabled)
	return err == nil && enabled
}

// CanAccessMovieCached 与 CanAccessMovie 语义一致：影片存在且所属库对该用户可见。
func (s *Store) CanAccessMovieCached(id int64) bool {
	lib, ok := s.MovieLibraryID(id)
	if !ok {
		return false
	}
	return s.CanAccessLibraryCached(lib)
}
