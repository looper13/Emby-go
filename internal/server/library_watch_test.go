package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"emby-go/internal/librarywatch"
	"emby-go/internal/scanner"
	"emby-go/internal/store"
)

func awaitLibraryWatch(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("timed out waiting for automatic library refresh")
}

func TestLibraryRefreshBatchesAcrossDirectories(t *testing.T) {
	for _, entry := range []string{"watch", "scrape"} {
		t.Run(entry, func(t *testing.T) {
			root := t.TempDir()
			var changes []librarywatch.Change
			for _, directory := range []string{"one", "two", "three"} {
				folder := filepath.Join(root, directory)
				if err := os.Mkdir(folder, 0755); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(folder, "movie.nfo")
				changes = append(changes, librarywatch.Change{Path: path})
				writeFile(t, filepath.Join(folder, "movie.strm"), "https://media.test/movie.mp4")
				writeFile(t, path, "<movie><title>Original</title></movie>")
			}
			app, server, token := newProbeTestApp(t, root)
			library, err := app.db.Library(1)
			if err != nil {
				t.Fatal(err)
			}
			const listPath = "/api/admin/items?library_id=1"
			if response, raw := embyRaw(t, server, http.MethodGet, listPath, token, ""); response.StatusCode != http.StatusOK || !strings.Contains(string(raw), "Original") {
				t.Fatalf("list before refresh: %d %s", response.StatusCode, raw)
			}
			var ids []int64
			for _, change := range changes {
				id, err := app.db.MovieIDByPath(strings.TrimSuffix(change.Path, ".nfo") + ".strm")
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, id)
				writeFile(t, change.Path, "<movie><title>Refreshed across folders</title></movie>")
			}
			version, _ := strconv.Atoi(app.db.Version("lib:1:version"))
			var mu sync.Mutex
			var logs []string
			previous := slog.Default()
			slog.SetDefault(slog.New(&captureHandler{mu: &mu, lines: &logs}))
			t.Cleanup(func() { slog.SetDefault(previous) })
			if entry == "watch" {
				err = app.refreshLibraryChanges(context.Background(), library, changes)
			} else {
				err = app.refreshScrapedMovies(ids)
			}
			if err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			batchLogs := strings.Count(strings.Join(logs, "\n"), "扫描落库批次耗时")
			mu.Unlock()
			updated, _ := strconv.Atoi(app.db.Version("lib:1:version"))
			if batchLogs != 1 || updated != version+1 {
				t.Fatalf("%s used %d write batches, library version %d -> %d", entry, batchLogs, version, updated)
			}
			response, raw := embyRaw(t, server, http.MethodGet, listPath, token, "")
			if response.StatusCode != http.StatusOK || strings.Count(string(raw), "Refreshed across folders") != len(changes) {
				t.Fatalf("list after refresh: %d %s", response.StatusCode, raw)
			}
		})
	}
}

func TestLibraryRefreshDiagnosticsAcrossDirectories(t *testing.T) {
	for _, mode := range []string{librarywatch.ModeRealtime, librarywatch.ModePolling} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			const count = scanner.FailureSampleLimit + 3
			var changes []librarywatch.Change
			for index := 0; index < count; index++ {
				path := filepath.Join(root, fmt.Sprintf("folder-%02d", index), "movie.nfo")
				if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
					t.Fatal(err)
				}
				writeFile(t, strings.TrimSuffix(path, ".nfo")+".strm", "http://media.test/movie.mp4")
				writeFile(t, path, "<movie><title>Original</title></movie>")
				changes = append(changes, librarywatch.Change{Path: path})
			}
			app, _, _ := newProbeTestApp(t, root)
			app.cfg.LibraryMonitorMode = mode
			library, err := app.db.Library(1)
			if err != nil {
				t.Fatal(err)
			}
			for _, change := range changes {
				writeFile(t, change.Path, "<movie><title>Broken")
			}
			err = app.refreshLibraryChanges(context.Background(), library, changes)
			if err == nil || librarywatch.ShouldRetry(err) || !strings.Contains(err.Error(), "显示 20 / 23 条") || !strings.Contains(err.Error(), changes[19].Path) || strings.Contains(err.Error(), changes[20].Path) {
				t.Fatalf("incorrect merged diagnostics: %v", err)
			}
			app.taskMu.Lock()
			last := app.tasks[0]
			app.taskMu.Unlock()
			wantType := "watch"
			if mode == librarywatch.ModePolling {
				wantType = "poll"
			}
			if last.Type != wantType || last.Status != "failed" || last.Error != err.Error() {
				t.Fatalf("diagnostics not retained for %s: %+v", mode, last)
			}
			fatalPath := filepath.Join(root, "z-not-a-directory")
			writeFile(t, fatalPath, "not a directory")
			err = app.refreshLibraryChanges(context.Background(), library, append(changes[:1:1], librarywatch.Change{Path: fatalPath, Directory: true}))
			if err == nil || !librarywatch.ShouldRetry(err) || !strings.Contains(err.Error(), fatalPath) || !strings.Contains(err.Error(), changes[0].Path) {
				t.Fatalf("fatal error lost its path, earlier failure, or retry semantics: %v", err)
			}
		})
	}
}

func TestLibraryRefreshItemFailuresCompleteOtherDirectories(t *testing.T) {
	root := t.TempDir()
	bad := filepath.Join(root, "a-bad", "movie.nfo")
	good := filepath.Join(root, "z-good", "movie.nfo")
	for _, path := range []string{bad, good} {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, strings.TrimSuffix(path, ".nfo")+".strm", "http://media.test/movie.mp4\n")
		writeFile(t, path, "<movie><title>Original</title><runtime>90</runtime></movie>")
	}
	app, server, token := newProbeTestApp(t, root)
	library, err := app.db.Library(1)
	if err != nil {
		t.Fatal(err)
	}
	badID, err := app.db.MovieIDByPath(strings.TrimSuffix(bad, ".nfo") + ".strm")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, bad, "<movie><title>Invalid</title><runtime>broken</runtime></movie>")
	writeFile(t, good, "<movie><title>Updated good</title></movie>")
	changes := []librarywatch.Change{{Path: bad}, {Path: good}}
	err = app.refreshLibraryChanges(context.Background(), library, changes)
	if err == nil || librarywatch.ShouldRetry(err) || !strings.Contains(err.Error(), "1 个条目处理失败") {
		t.Fatalf("expected completed partial failure, got %v", err)
	}
	before, err := app.db.Movie(badID)
	if err != nil || before.Title != "Original" || before.RuntimeSeconds != 5400 {
		t.Fatalf("bad NFO overwrote old index: %+v, %v", before, err)
	}
	movies, count, err := app.db.SearchAll(1, "Updated good", "", "title", false, 10, 0)
	if err != nil || count != 1 || len(movies) != 1 {
		t.Fatalf("bad directory blocked later valid directory: %+v, %d, %v", movies, count, err)
	}
	app.taskMu.Lock()
	last := app.tasks[0]
	app.taskMu.Unlock()
	if last.Type != "watch" || last.Status != "failed" || last.Error == "" {
		t.Fatalf("partial failure disappeared from task history: %+v", last)
	}
	for _, detail := range []string{filepath.Dir(bad), bad, "读取或解析 NFO", "broken", "显示 1 / 1 条"} {
		if !strings.Contains(last.Error, detail) {
			t.Errorf("task error is missing %q: %s", detail, last.Error)
		}
	}
	response, raw := embyRaw(t, server, http.MethodGet, "/api/admin/tasks", token, "")
	var history struct {
		Items []task `json:"items"`
	}
	if err := json.Unmarshal(raw, &history); err != nil || response.StatusCode != http.StatusOK || len(history.Items) == 0 || history.Items[0].Error != last.Error {
		t.Fatalf("failure details did not reach task API: %s, %v", raw, err)
	}
	app.scanMu.RLock()
	status := app.scanStatus
	app.scanMu.RUnlock()
	if status.Running || status.Failed != 1 || status.Updated != 1 || status.Done != 2 {
		t.Fatalf("incorrect completed partial progress: %+v", status)
	}
	writeFile(t, bad, "<movie><title>Fixed</title><runtime>94分</runtime></movie>")
	if err := app.refreshLibraryChanges(context.Background(), library, []librarywatch.Change{{Path: bad}}); err != nil {
		t.Fatal(err)
	}
	after, err := app.db.Movie(badID)
	if err != nil || after.Title != "Fixed" || after.RuntimeSeconds != 5640 {
		t.Fatalf("fixed file did not recover: %+v, %v", after, err)
	}
	// A missing child directory is a valid deletion event; an unavailable
	// library root is an unfinished refresh and must retain its events.
	unavailable := library
	unavailable.Path = filepath.Join(root, "missing-root")
	if err := app.refreshLibraryChanges(context.Background(), unavailable, []librarywatch.Change{{Path: unavailable.Path, Directory: true}}); !librarywatch.ShouldRetry(err) {
		t.Fatalf("unfinished directory refresh must still retry: %v", err)
	}
}

func TestLibraryWatchEndToEnd(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.strm"), "http://media.test/a.mp4\n")
	writeFile(t, filepath.Join(root, "a.nfo"), "<movie><title>A</title></movie>")
	app, server, token := newProbeTestApp(t, root)
	app.startLibraryMonitoring()
	awaitLibraryWatch(t, func() bool {
		app.taskMu.Lock()
		defer app.taskMu.Unlock()
		return len(app.tasks) > 0 && app.tasks[0].Type == "watch" && app.tasks[0].Status == "success"
	})
	find := func(title string) (store.Movie, bool) {
		movies, _, err := app.db.SearchAll(0, "", "", "title", false, 100, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, movie := range movies {
			if movie.Title == title {
				return movie, true
			}
		}
		return store.Movie{}, false
	}
	version := app.db.Version("lib:1:version")
	for attempt := 0; attempt < 4; attempt++ {
		writeFile(t, filepath.Join(root, "a.nfo"), "<movie><title>Burst "+strconv.Itoa(attempt)+"</title></movie>")
	}
	awaitLibraryWatch(t, func() bool { _, found := find("Burst 3"); return found })
	awaitLibraryWatch(t, func() bool { return !app.scanning() })
	oldVersion, _ := strconv.Atoi(version)
	newVersion, _ := strconv.Atoi(app.db.Version("lib:1:version"))
	if newVersion != oldVersion+1 {
		t.Fatalf("burst should produce one index update: version %d -> %d", oldVersion, newVersion)
	}
	awaitLibraryWatch(t, func() bool { return app.claimNFO("watch-test") })
	defer app.releaseNFO("watch-test")
	writeFile(t, filepath.Join(root, "a.nfo"), "<movie><title>After busy</title></movie>")
	time.Sleep(1300 * time.Millisecond)
	if _, found := find("After busy"); found {
		t.Fatal("watcher bypassed NFO write gate")
	}
	app.releaseNFO("watch-test")
	awaitLibraryWatch(t, func() bool { _, found := find("After busy"); return found })
	directory := filepath.Join(root, "new", "child")
	if err := os.MkdirAll(directory, 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(directory, "movie.strm"), "http://media.test/movie.mp4\n")
	writeFile(t, filepath.Join(directory, "movie.nfo"), "<movie><title>Nested</title></movie>")
	awaitLibraryWatch(t, func() bool { _, found := find("Nested"); return found })
	awaitLibraryWatch(t, func() bool { return !app.scanning() })
	renamed := filepath.Join(root, "renamed")
	if err := os.Rename(filepath.Join(root, "new"), renamed); err != nil {
		t.Fatal(err)
	}
	awaitLibraryWatch(t, func() bool {
		movie, found := find("Nested")
		return found && movie.SourcePath == filepath.Join(renamed, "child", "movie.strm")
	})
	writeFile(t, filepath.Join(renamed, "child", "movie.nfo"), "<movie><title>Moved edit</title></movie>")
	awaitLibraryWatch(t, func() bool { _, found := find("Moved edit"); return found })
	for _, name := range []string{"child/movie.strm", "child/movie.nfo", "child"} {
		if err := os.Remove(filepath.Join(renamed, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(renamed); err != nil {
		t.Fatal(err)
	}
	awaitLibraryWatch(t, func() bool { _, found := find("Moved edit"); return !found })
	if _, found := find("After busy"); !found {
		t.Fatal("subtree deletion removed unrelated movie")
	}
	privatePoster := filepath.Join(root, "a-poster.jpg")
	writeJPEGImage(t, privatePoster, 40, 80)
	awaitLibraryWatch(t, func() bool {
		movie, found := find("After busy")
		return found && app.movieCovers(movie).PosterPath == privatePoster
	})
	otherRoot := t.TempDir()
	writeFile(t, filepath.Join(otherRoot, "other.strm"), "http://media.test/other.mp4\n")
	writeFile(t, filepath.Join(otherRoot, "other.nfo"), "<movie><title>New library</title></movie>")
	body, err := json.Marshal(map[string]string{"Name": "other", "Path": otherRoot})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodPost, server.URL+"/api/admin/libraries", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Emby-Token", token)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("add library: %d", response.StatusCode)
	}
	awaitLibraryWatch(t, func() bool { _, found := find("New library"); return found })
	awaitLibraryWatch(t, func() bool { return !app.scanning() && app.nfoBusyOwner() == "" })
	request, err = http.NewRequest(http.MethodDelete, server.URL+"/api/admin/libraries/1", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("X-Emby-Token", token)
	response, err = http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("delete library: %d", response.StatusCode)
	}
	app.watchMu.Lock()
	stopped := app.monitors[1] == nil
	app.watchMu.Unlock()
	if !stopped {
		t.Fatal("deleted library is still monitored")
	}
}

func TestLibraryWatchCanBeDisabled(test *testing.T) {
	for _, mode := range []string{librarywatch.ModeRealtime, librarywatch.ModePolling} {
		test.Run(mode, func(test *testing.T) {
			app, _, _ := newProbeTestApp(test, test.TempDir())
			app.cfg.DisableLibraryMonitor = true
			app.cfg.LibraryMonitorMode = mode
			app.startLibraryMonitoring()
			app.watchMu.Lock()
			defer app.watchMu.Unlock()
			if len(app.monitors) != 0 {
				test.Fatal("disabled library monitoring started watchers")
			}
		})
	}
}

func TestLibraryPollingEndToEnd(test *testing.T) {
	root := test.TempDir()
	if err := os.Mkdir(filepath.Join(root, "old"), 0755); err != nil {
		test.Fatal(err)
	}
	for name, title := range map[string]string{"a": "A", "b": "B", "deleted": "Deleted", "old/movie": "Moved"} {
		writeFile(test, filepath.Join(root, name+".strm"), "http://media.test/movie.mp4\n")
		writeFile(test, filepath.Join(root, name+".nfo"), "<movie><title>"+title+"</title></movie>")
	}
	app, server, token := newProbeTestApp(test, root)
	app.cfg.LibraryMonitorMode = librarywatch.ModePolling
	app.startLibraryMonitoring()
	awaitLibraryWatch(test, func() bool {
		app.taskMu.Lock()
		defer app.taskMu.Unlock()
		return len(app.tasks) > 0 && app.tasks[0].Type == "poll" && app.tasks[0].Status == "success"
	})
	response, raw := embyRaw(test, server, http.MethodGet, "/api/admin/settings", token, "")
	var settings map[string]any
	if err := json.Unmarshal(raw, &settings); err != nil || response.StatusCode != http.StatusOK || settings["library_monitor_mode"] != "polling" || settings["disable_library_monitor"] != false {
		test.Fatalf("monitor settings = %s, err=%v", raw, err)
	}
	find := func(title string) (store.Movie, bool) {
		movies, _, err := app.db.SearchAll(0, "", "", "title", false, 100, 0)
		if err != nil {
			test.Fatal(err)
		}
		for _, movie := range movies {
			if movie.Title == title {
				return movie, true
			}
		}
		return store.Movie{}, false
	}
	unchanged, found := find("B")
	if !found {
		test.Fatal("initial movie missing")
	}
	for attempt := 0; attempt < 4; attempt++ {
		writeFile(test, filepath.Join(root, "a.nfo"), "<movie><title>Polling "+strconv.Itoa(attempt)+"</title></movie>")
	}
	for _, name := range []string{"deleted.strm", "deleted.nfo"} {
		if err := os.Remove(filepath.Join(root, name)); err != nil {
			test.Fatal(err)
		}
	}
	renamed := filepath.Join(root, "renamed")
	if err := os.Rename(filepath.Join(root, "old"), renamed); err != nil {
		test.Fatal(err)
	}
	nested := filepath.Join(root, "new", "child")
	if err := os.MkdirAll(nested, 0755); err != nil {
		test.Fatal(err)
	}
	writeFile(test, filepath.Join(nested, "movie.strm"), "http://media.test/new.mp4\n")
	writeFile(test, filepath.Join(nested, "movie.nfo"), "<movie><title>New</title></movie>")
	time.Sleep(1500 * time.Millisecond)
	if _, found := find("Polling 3"); found {
		test.Fatal("polling mode unexpectedly used immediate filesystem notifications")
	}
	deadline := time.Now().Add(librarywatch.DefaultPollInterval + 5*time.Second)
	for {
		_, updated := find("Polling 3")
		_, added := find("New")
		_, deleted := find("Deleted")
		moved, exists := find("Moved")
		if updated && added && !deleted && exists && moved.SourcePath == filepath.Join(renamed, "movie.strm") && !app.scanning() {
			break
		}
		if time.Now().After(deadline) {
			test.Fatal("30 second polling did not reconcile file updates, deletion and directory moves")
		}
		time.Sleep(25 * time.Millisecond)
	}
	if after, exists := find("B"); !exists || after.ID != unchanged.ID || after.UpdatedAt != unchanged.UpdatedAt {
		test.Fatal("local refresh rewrote the unaffected movie")
	}
	otherRoot := test.TempDir()
	writeFile(test, filepath.Join(otherRoot, "other.strm"), "http://media.test/other.mp4\n")
	writeFile(test, filepath.Join(otherRoot, "other.nfo"), "<movie><title>Other library</title></movie>")
	body, err := json.Marshal(map[string]string{"Name": "other", "Path": otherRoot})
	if err != nil {
		test.Fatal(err)
	}
	if response, raw := embyRaw(test, server, http.MethodPost, "/api/admin/libraries", token, string(body)); response.StatusCode != http.StatusOK {
		test.Fatalf("add polled library: %d %s", response.StatusCode, raw)
	}
	awaitLibraryWatch(test, func() bool { _, found := find("Other library"); return found })
	if response, raw := embyRaw(test, server, http.MethodDelete, "/api/admin/libraries/1", token, ""); response.StatusCode != http.StatusNoContent {
		test.Fatalf("delete polled library: %d %s", response.StatusCode, raw)
	}
	app.watchMu.Lock()
	defer app.watchMu.Unlock()
	if app.monitors[1] != nil {
		test.Fatal("deleted library is still being polled")
	}
}
