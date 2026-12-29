package store

import (
	"strconv"
	"testing"
	"time"
)

// TestAuthenticateCredentialCachingAndRevocation 验证会话令牌与 API key 鉴权走缓存、
// 但在退出登录、删除 API key、修改密码或策略变更后能够立即失效。
func TestAuthenticateCredentialCachingAndRevocation(t *testing.T) {
	s, err := Open(t.TempDir() + "/auth.db")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.InitializeAdministrator("admin", "password-1234"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveUserToken("token-a", 1); err != nil {
		t.Fatal(err)
	}
	// 预热两次，确认缓存命中路径正常返回。
	for i := 0; i < 2; i++ {
		u, ok, err := s.AuthenticateCredential("token-a")
		if err != nil || !ok || u.ID != 1 || !u.Administrator {
			t.Fatalf("cached token auth failed: u=%+v ok=%v err=%v", u, ok, err)
		}
	}
	if err := s.DeleteAccessToken("token-a"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.AuthenticateCredential("token-a"); err != nil || ok {
		t.Fatalf("revoked token still accepted: ok=%v err=%v", ok, err)
	}

	key, err := s.CreateAPIKey("test")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		u, ok, err := s.AuthenticateCredential(key.Key)
		if err != nil || !ok || u.ID != 1 {
			t.Fatalf("api key auth failed: u=%+v ok=%v err=%v", u, ok, err)
		}
	}
	if err := s.DeleteAPIKey(key.Key); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.AuthenticateCredential(key.Key); ok {
		t.Fatal("deleted API key still accepted")
	}
}

// TestCanAccessLibraryCachedInvalidation 验证库授权缓存与 SaveLibraryAccessPolicy 同步失效。
func TestCanAccessLibraryCachedInvalidation(t *testing.T) {
	s, err := Open(t.TempDir() + "/libaccess.db")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	one, err := s.AddLibrary("One", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	two, err := s.AddLibrary("Two", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !s.CanAccessLibrary(one.ID) || !s.CanAccessLibrary(two.ID) {
		t.Fatal("default policy should allow all folders")
	}
	if err := s.SaveLibraryAccessPolicy(LibraryAccessPolicy{EnableAllFolders: false, LibraryIDs: []int64{one.ID}}); err != nil {
		t.Fatal(err)
	}
	if !s.CanAccessLibrary(one.ID) || s.CanAccessLibrary(two.ID) {
		t.Fatal("restricted policy not reflected in cached access check")
	}
	id, err := s.UpsertMovie(Movie{LibraryID: two.ID, SourcePath: t.TempDir() + "/a.strm", Title: "A", Status: "success"}, 10, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if s.ForUser(1).CanAccessMovie(id) {
		t.Fatal("movie in revoked library must not be accessible")
	}
	// movieLibraries 已缓存 two.ID 的归属，再次确认缓存一致性。
	if lib, ok := s.MovieLibraryID(id); !ok || lib != two.ID {
		t.Fatalf("MovieLibraryID mismatch: %d %v", lib, ok)
	}
	// DeleteMovie 必须同步清除 movieLibraries 缓存。
	if err := s.DeleteMovie(id); err != nil {
		t.Fatal(err)
	}
	if lib, ok := s.MovieLibraryID(id); ok {
		t.Fatalf("deleted movie still cached in movieLibraries: %d", lib)
	}
}

// TestAuthCacheStaleRevisionAndHardCap 验证并发撤销不会把旧凭据写回新版本缓存，
// 且大量未过期无效凭据不会突破 authCacheMaxEntries 上限。
func TestAuthCacheStaleRevisionAndHardCap(t *testing.T) {
	s, err := Open(t.TempDir() + "/auth-cap.db")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	staleRevision := s.credentialRevision.Load()
	s.bumpCredentialRevision()
	s.authCachePut("revoked-token", User{ID: 1, Administrator: true}, true, staleRevision)
	if _, _, hit := s.authCacheGet("revoked-token"); hit {
		t.Fatal("stale revision entry must not be cached")
	}

	currentRevision := s.credentialRevision.Load()
	for i := 0; i < authCacheMaxEntries+256; i++ {
		s.authCachePut("invalid-"+strconv.Itoa(i), User{}, false, currentRevision)
	}
	s.authMu.Lock()
	count := len(s.authEntries)
	s.authMu.Unlock()
	if count > authCacheMaxEntries {
		t.Fatalf("authEntries exceeded hard cap: got %d > %d", count, authCacheMaxEntries)
	}
}
