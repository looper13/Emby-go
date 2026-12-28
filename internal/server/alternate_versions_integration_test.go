package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"emby-go/internal/probe"
	"emby-go/internal/scanner"
	"emby-go/internal/store"
)

// alternatePlaybackFixture owns a scanned logical movie with primary, C, and U STRM sources.
type alternatePlaybackFixture struct {
	app     *App
	token   string
	library store.Library
	movie   store.Movie
	paths   map[string]string
}

// alternateSourceView captures the Emby source fields needed by these regressions.
type alternateSourceView struct {
	ID          string           `json:"Id"`
	ItemID      string           `json:"ItemId"`
	Name        string           `json:"Name"`
	Path        string           `json:"Path"`
	Container   string           `json:"Container"`
	ExternalURL string           `json:"ExternalStreamUrl"`
	Runtime     int64            `json:"RunTimeTicks"`
	Streams     []map[string]any `json:"MediaStreams"`
}

// alternateItemView captures one item or PlaybackInfo response containing media sources.
type alternateItemView struct {
	ID      string                `json:"Id"`
	Sources []alternateSourceView `json:"MediaSources"`
	Session string                `json:"PlaySessionId"`
}

// newAlternatePlaybackFixture scans one folder-name anchor and its supported version siblings.
// t owns resources, proxy controls library proxying, and each URL populates its corresponding STRM.
// The returned fixture holds the authorized app, library, primary movie, and source paths.
func newAlternatePlaybackFixture(t *testing.T, proxy bool, mainURL, cURL, uURL string) alternatePlaybackFixture {
	t.Helper()
	app, token := librarySettingsApp(t)
	root := t.TempDir()
	directory := filepath.Join(root, "ABC-123")
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	paths := map[string]string{
		"main": filepath.Join(directory, "ABC-123.strm"),
		"C":    filepath.Join(directory, "ABC-123-C.strm"),
		"U":    filepath.Join(directory, "ABC-123 - U.strm"),
	}
	writeFile(t, paths["main"], mainURL)
	writeFile(t, paths["C"], cURL)
	writeFile(t, paths["U"], uURL)
	writeFile(t, filepath.Join(directory, "ABC-123.nfo"), "<movie><title>Version Fixture</title><runtime>10</runtime><fileinfo><streamdetails><video><codec>h264</codec></video><audio><codec>aac</codec></audio></streamdetails></fileinfo></movie>")
	var headers map[string]string
	if proxy {
		headers = map[string]string{"Referer": "https://player.test/"}
	}
	library, err := app.db.AddDirectoryLibrary("Versions", []string{root}, store.LibraryMovies, proxy, false, headers)
	if err != nil {
		t.Fatal(err)
	}
	result, err := scanner.Scan(context.Background(), app.db, library)
	if err != nil || result.Added != 1 {
		t.Fatalf("scan version fixture: result=%+v err=%v", result, err)
	}
	id, err := app.db.MovieIDByPath(paths["main"])
	if err != nil {
		t.Fatal(err)
	}
	movie, err := app.db.Movie(id)
	if err != nil || len(movie.AlternateVersions) != 2 {
		t.Fatalf("primary versions: movie=%+v err=%v", movie, err)
	}
	return alternatePlaybackFixture{app: app, token: token, library: library, movie: movie, paths: paths}
}

// alternateItemRequest reads a successful item or PlaybackInfo response.
// t owns assertions, fixture supplies the app and credentials, method and endpoint select a route, and body is optional JSON.
// It returns the decoded response and fails when the request or JSON decoding fails.
func alternateItemRequest(t *testing.T, fixture alternatePlaybackFixture, method, endpoint, body string) alternateItemView {
	t.Helper()
	response := accountRequest(fixture.app, method, endpoint, fixture.token, body)
	if response.Code != http.StatusOK {
		t.Fatalf("%s %s: %d %s", method, endpoint, response.Code, response.Body)
	}
	var result alternateItemView
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode %s: %v", endpoint, err)
	}
	return result
}

// alternateListRequest reads an Emby list envelope or Latest's array response.
// t owns assertions, fixture supplies credentials, and endpoint selects the list route.
// It returns decoded items and fails on unsuccessful HTTP or invalid JSON responses.
func alternateListRequest(t *testing.T, fixture alternatePlaybackFixture, endpoint string) []alternateItemView {
	t.Helper()
	response := accountRequest(fixture.app, http.MethodGet, endpoint, fixture.token, "")
	if response.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", endpoint, response.Code, response.Body)
	}
	var items []alternateItemView
	if strings.HasPrefix(strings.TrimSpace(response.Body.String()), "[") {
		if err := json.Unmarshal(response.Body.Bytes(), &items); err != nil {
			t.Fatalf("decode %s: %v", endpoint, err)
		}
		return items
	}
	var envelope struct{ Items []alternateItemView }
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode %s: %v", endpoint, err)
	}
	return envelope.Items
}

// TestAlternateVersionsItemAndPlaybackAPI verifies list, detail, selection, metadata, and source ownership.
// t owns the temporary application and all API assertions.
func TestAlternateVersionsItemAndPlaybackAPI(t *testing.T) {
	fixture := newAlternatePlaybackFixture(t, false, "https://fixture.invalid/main.mp4", "https://fixture.invalid/c.mkv", "https://fixture.invalid/u.webm")
	id := strconv.FormatInt(fixture.movie.ID, 10)
	mainID := "mediasource_" + id
	cID := alternateMediaSourceID(fixture.paths["C"])
	uID := alternateMediaSourceID(fixture.paths["U"])
	for _, endpoint := range []string{"/Items", "/Users/1/Items/Latest"} {
		items := alternateListRequest(t, fixture, endpoint)
		if len(items) != 1 || items[0].ID != id || items[0].Sources != nil {
			t.Fatalf("default source projection %s: %+v", endpoint, items)
		}
	}
	for _, endpoint := range []string{"/Items?Fields=MediaSources", "/emby/users/1/items?Fields=MediaSources", "/Users/1/Items/Latest?Fields=MediaSources"} {
		items := alternateListRequest(t, fixture, endpoint)
		if len(items) != 1 || items[0].ID != id || len(items[0].Sources) != 3 || items[0].Sources[0].ID != mainID {
			t.Fatalf("multi-version list %s: %+v", endpoint, items)
		}
		for index, expectedID := range []string{mainID, cID, uID} {
			if items[0].Sources[index].ID != expectedID {
				t.Fatalf("list source order %s at %d: %+v", endpoint, index, items[0].Sources)
			}
		}
	}
	for _, endpoint := range []string{"/Items/" + id, "/emby/Users/1/Items/" + id} {
		item := alternateItemRequest(t, fixture, http.MethodGet, endpoint, "")
		if item.ID != id || len(item.Sources) != 3 || item.Sources[0].ID != mainID {
			t.Fatalf("multi-version detail %s: %+v", endpoint, item)
		}
	}
	playbackPath := "/Items/" + id + "/PlaybackInfo"
	for _, request := range []struct{ method, endpoint, body, selected string }{
		{http.MethodGet, playbackPath, "", mainID},
		{http.MethodGet, "/emby" + playbackPath + "?MediaSourceId=" + url.QueryEscape(cID), "", cID},
		{http.MethodPost, playbackPath, `{"MediaSourceId":"` + uID + `"}`, uID},
	} {
		playback := alternateItemRequest(t, fixture, request.method, request.endpoint, request.body)
		if len(playback.Sources) != 3 || playback.Sources[0].ID != request.selected || playback.Session == "" {
			t.Fatalf("selected source order: %+v", playback)
		}
		expectedOrder := []string{request.selected}
		for _, sourceID := range []string{mainID, cID, uID} {
			if sourceID != request.selected {
				expectedOrder = append(expectedOrder, sourceID)
			}
		}
		for index, expectedID := range expectedOrder {
			if playback.Sources[index].ID != expectedID {
				t.Fatalf("playback source order at %d: got=%+v want=%v", index, playback.Sources, expectedOrder)
			}
		}
		seen := make(map[string]alternateSourceView)
		for _, source := range playback.Sources {
			seen[source.ID] = source
			if source.ItemID != id || source.ExternalURL == "" {
				t.Fatalf("source lost logical item identity or external URL: %+v", source)
			}
		}
		if seen[mainID].Path != fixture.paths["main"] || seen[mainID].Runtime != 600*10000000 || len(seen[mainID].Streams) != 2 {
			t.Fatalf("primary source lost its own metadata: %+v", seen[mainID])
		}
		if seen[cID].Container != "mkv" || seen[cID].Name != "C" || seen[cID].Runtime != 0 || len(seen[cID].Streams) != 1 || seen[uID].Container != "webm" {
			t.Fatalf("alternate inherited primary media information: %+v", seen)
		}
	}
	conflict := accountRequest(fixture.app, http.MethodPost, playbackPath+"?MediaSourceId="+cID, fixture.token, `{"MediaSourceId":"`+uID+`"}`)
	if conflict.Code != http.StatusBadRequest {
		t.Fatalf("conflicting query/body sources: %d %s", conflict.Code, conflict.Body)
	}
	otherPath := filepath.Join(fixture.library.Path, "Other.strm")
	writeFile(t, otherPath, "https://fixture.invalid/other.mp4")
	writeFile(t, strings.TrimSuffix(otherPath, ".strm")+".nfo", "<movie><title>Other</title></movie>")
	if _, err := scanner.Scan(context.Background(), fixture.app.db, fixture.library); err != nil {
		t.Fatal(err)
	}
	otherID, err := fixture.app.db.MovieIDByPath(otherPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []string{
		playbackPath + "?MediaSourceId=foreign",
		"/Items/" + strconv.FormatInt(otherID, 10) + "/PlaybackInfo?MediaSourceId=" + cID,
		"/Videos/" + strconv.FormatInt(otherID, 10) + "/stream?MediaSourceId=" + cID,
	} {
		response := accountRequest(fixture.app, http.MethodGet, endpoint, fixture.token, "")
		if response.Code != http.StatusNotFound || response.Header().Get("Location") != "" {
			t.Fatalf("foreign source accepted by %s: %d %s", endpoint, response.Code, response.Body)
		}
	}
}

// TestAlternateVersionsRedirectAliasesAndRevocation verifies stream aliases and removed-source rejection.
// t owns the temporary library, second user, and rescan assertions.
func TestAlternateVersionsRedirectAliasesAndRevocation(t *testing.T) {
	fixture := newAlternatePlaybackFixture(t, false, "https://fixture.invalid/main.mp4", "https://fixture.invalid/c.mkv", "https://fixture.invalid/u.webm")
	id := strconv.FormatInt(fixture.movie.ID, 10)
	cID := alternateMediaSourceID(fixture.paths["C"])
	for _, prefix := range []string{"", "/emby"} {
		for _, videos := range []string{"/Videos/", "/videos/"} {
			for _, extension := range []string{"", ".mp4"} {
				for _, method := range []string{http.MethodGet, http.MethodHead} {
					for _, selection := range []struct{ sourceID, target string }{{"mediasource_" + id, "https://fixture.invalid/main.mp4"}, {cID, "https://fixture.invalid/c.mkv"}} {
						endpoint := prefix + videos + id + "/stream" + extension + "?MediaSourceId=" + selection.sourceID
						response := accountRequest(fixture.app, method, endpoint, fixture.token, "")
						if response.Code != http.StatusFound || response.Header().Get("Location") != selection.target {
							t.Fatalf("redirect %s %s: %d location=%q", method, endpoint, response.Code, response.Header().Get("Location"))
						}
					}
				}
			}
		}
	}
	viewer, err := fixture.app.db.CreateUser("alternate-viewer", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.app.db.ForUser(viewer.ID).SaveLibraryAccessPolicy(store.LibraryAccessPolicy{}); err != nil {
		t.Fatal(err)
	}
	const viewerToken = "alternate-viewer-fixture-token"
	if err := fixture.app.db.SaveUserToken(viewerToken, viewer.ID); err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []string{"/Items/" + id + "/PlaybackInfo?MediaSourceId=" + cID, "/Videos/" + id + "/stream?MediaSourceId=" + cID} {
		response := accountRequest(fixture.app, http.MethodGet, endpoint, viewerToken, "")
		if response.Code != http.StatusNotFound {
			t.Fatalf("version bypassed library policy %s: %d %s", endpoint, response.Code, response.Body)
		}
	}
	if err := os.Remove(fixture.paths["C"]); err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(context.Background(), fixture.app.db, fixture.library); err != nil {
		t.Fatal(err)
	}
	playback := alternateItemRequest(t, fixture, http.MethodGet, "/Items/"+id+"/PlaybackInfo", "")
	if len(playback.Sources) != 2 || playback.Sources[0].ID != "mediasource_"+id || playback.Sources[1].ID != alternateMediaSourceID(fixture.paths["U"]) {
		t.Fatalf("source removal changed surviving identities: %+v", playback)
	}
	for _, endpoint := range []string{"/Items/" + id + "/PlaybackInfo?MediaSourceId=" + cID, "/Videos/" + id + "/stream?MediaSourceId=" + cID} {
		response := accountRequest(fixture.app, http.MethodGet, endpoint, fixture.token, "")
		if response.Code != http.StatusNotFound || response.Header().Get("Location") != "" {
			t.Fatalf("removed version remained playable: %s %d", endpoint, response.Code)
		}
	}
}

// TestAlternateVersionsProxyExternalAndHLSSource verifies source-specific proxy URLs and HLS revocation.
// t owns the local origin, library, proxy capability, and removal assertions.
func TestAlternateVersionsProxyExternalAndHLSSource(t *testing.T) {
	var originRequests atomic.Int32
	// w receives the fixture media bytes, and r supplies the path and forwarded library headers.
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originRequests.Add(1)
		if r.Header.Get("Referer") != "https://player.test/" {
			t.Errorf("alternate proxy lost library header: %v", r.Header)
		}
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:4,\nsegment.ts\n#EXT-X-ENDLIST\n")
			return
		}
		_, _ = io.WriteString(w, r.URL.Path)
	}))
	t.Cleanup(origin.Close)
	fixture := newAlternatePlaybackFixture(t, true, origin.URL+"/main.mp4", origin.URL+"/c.m3u8", origin.URL+"/u.webm")
	id := strconv.FormatInt(fixture.movie.ID, 10)
	cID := alternateMediaSourceID(fixture.paths["C"])
	playback := alternateItemRequest(t, fixture, http.MethodPost, "/emby/Items/"+id+"/PlaybackInfo", `{"MediaSourceId":"`+cID+`"}`)
	if len(playback.Sources) != 3 || originRequests.Load() != 0 {
		t.Fatalf("proxy playback fetched origin or lost a version: %+v calls=%d", playback, originRequests.Load())
	}
	for _, source := range playback.Sources {
		external, err := url.Parse(source.ExternalURL)
		if err != nil || external.Path != "/emby/Videos/"+id+"/stream" || external.Query().Get("MediaSourceId") != source.ID || external.Query().Get("api_key") != fixture.token {
			t.Fatalf("external URL selected the wrong source: %+v err=%v", source, err)
		}
		proxiedPath, err := url.Parse(source.Path)
		if err != nil || proxiedPath.Query().Get("MediaSourceId") != source.ID {
			t.Fatalf("proxy DTO Path lost source identity: %+v err=%v", source, err)
		}
	}
	response := accountRequest(fixture.app, http.MethodGet, "/Videos/"+id+"/stream?MediaSourceId="+cID, fixture.token, "")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "#EXTM3U") {
		t.Fatalf("alternate HLS proxy: %d %s", response.Code, response.Body)
	}
	resource := hlsProxyURLInBody(t, response.Body.String())
	resourceResponse := accountRequest(fixture.app, http.MethodGet, resource, "", "")
	if resourceResponse.Code != http.StatusOK || resourceResponse.Body.String() != "/segment.ts" {
		t.Fatalf("alternate HLS resource: %d %s", resourceResponse.Code, resourceResponse.Body)
	}
	if err := os.Remove(fixture.paths["C"]); err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(context.Background(), fixture.app.db, fixture.library); err != nil {
		t.Fatal(err)
	}
	before := originRequests.Load()
	resourceResponse = accountRequest(fixture.app, http.MethodGet, resource, "", "")
	if resourceResponse.Code != http.StatusNotFound || originRequests.Load() != before {
		t.Fatalf("removed source retained HLS capability: %d calls=%d -> %d", resourceResponse.Code, before, originRequests.Load())
	}
}

// TestAlternateVersionsSubtitleAndAudioSelection verifies source-specific track indexes and capabilities.
// t owns the temporary library, probe caches, local subtitles, and simulated audio process permit.
func TestAlternateVersionsSubtitleAndAudioSelection(t *testing.T) {
	fixture := newAlternatePlaybackFixture(t, false, "https://fixture.invalid/main.mp4", "https://fixture.invalid/c.mkv", "https://fixture.invalid/u.webm")
	id := strconv.FormatInt(fixture.movie.ID, 10)
	cID := alternateMediaSourceID(fixture.paths["C"])
	writeFile(t, strings.TrimSuffix(fixture.paths["main"], ".strm")+".eng.srt", "1\n00:00:01,000 --> 00:00:02,000\nprimary subtitle\n")
	writeFile(t, strings.TrimSuffix(fixture.paths["C"], ".strm")+".eng.srt", "1\n00:00:01,000 --> 00:00:02,000\nalternate subtitle\n")
	raw := json.RawMessage(`{"streams":[{"index":0,"codec_type":"video","codec_name":"h264"},{"index":4,"codec_type":"audio","codec_name":"aac","tags":{"language":"jpn"}},{"index":9,"codec_type":"audio","codec_name":"aac","tags":{"language":"eng"}}]}`)
	if err := saveMediaInfo(fixture.paths["C"], "https://fixture.invalid/c.mkv", raw); err != nil {
		t.Fatal(err)
	}
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fixture.app.cfg.FFmpegEnabled, fixture.app.cfg.FFmpegPath, fixture.app.cfg.PlaybackConcurrency = true, program, 1
	playback := alternateItemRequest(t, fixture, http.MethodGet, "/Items/"+id+"/PlaybackInfo?MediaSourceId="+cID+"&AudioStreamIndex=2", "")
	selected := playback.Sources[0]
	if selected.ID != cID || len(selected.Streams) != 4 || selected.Streams[2]["ContainerIndex"] != float64(9) {
		t.Fatalf("alternate source lost its own track indexes: %+v", selected)
	}
	delivery := ""
	for _, stream := range selected.Streams {
		if stream["Type"] == "Subtitle" && stream["IsExternal"] == true {
			delivery, _ = stream["DeliveryUrl"].(string)
		}
	}
	if !strings.Contains(delivery, "/"+cID+"/") {
		t.Fatalf("alternate subtitle points at another source: %q", delivery)
	}
	response := accountRequest(fixture.app, http.MethodGet, delivery, "", "")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "alternate subtitle") {
		t.Fatalf("signed alternate subtitle: %d %s", response.Code, response.Body)
	}
	wrongSource := strings.Replace(delivery, "/"+cID+"/", "/mediasource_"+id+"/", 1)
	response = accountRequest(fixture.app, http.MethodGet, wrongSource, "", "")
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("subtitle capability changed source: %d %s", response.Code, response.Body)
	}
	release, ok := fixture.app.acquireMediaProcess()
	if !ok {
		t.Fatal("could not reserve the audio process permit")
	}
	t.Cleanup(release)
	// A reserved permit proves valid selected tracks reach processing without starting an executable.
	for _, request := range []struct {
		method, endpoint, body string
		want                   int
	}{
		{http.MethodPost, "/Videos/" + id + "/Playback", `{"MediaSourceId":"` + cID + `","AudioStreamIndex":2}`, http.StatusTooManyRequests},
		{http.MethodPost, "/Videos/" + id + "/Playback?MediaSourceId=" + cID, `{"AudioStreamIndex":2}`, http.StatusTooManyRequests},
		{http.MethodGet, "/Videos/" + id + "/master.m3u8?MediaSourceId=" + cID + "&AudioStreamIndex=2", "", http.StatusTooManyRequests},
		{http.MethodPost, "/Videos/" + id + "/Playback", `{"AudioStreamIndex":2}`, http.StatusBadRequest},
		{http.MethodPost, "/Videos/" + id + "/Playback", `{"MediaSourceId":"foreign","AudioStreamIndex":2}`, http.StatusNotFound},
		{http.MethodPost, "/Videos/" + id + "/Playback?MediaSourceId=" + cID, `{"MediaSourceId":"mediasource_` + id + `","AudioStreamIndex":2}`, http.StatusBadRequest},
	} {
		response = accountRequest(fixture.app, request.method, request.endpoint, fixture.token, request.body)
		if response.Code != request.want {
			t.Fatalf("audio source selection %s %s: %d want=%d %s", request.method, request.endpoint, response.Code, request.want, response.Body)
		}
	}
	if err := os.Remove(fixture.paths["C"]); err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(context.Background(), fixture.app.db, fixture.library); err != nil {
		t.Fatal(err)
	}
	response = accountRequest(fixture.app, http.MethodGet, delivery, "", "")
	if response.Code != http.StatusNotFound {
		t.Fatalf("removed source retained subtitle capability: %d %s", response.Code, response.Body)
	}
}

// TestAlternateVersionsAudioHLSRevocation verifies cached audio output rechecks the selected source.
// t owns synthetic completed audio sessions and removes one scanned version before rereading its output.
func TestAlternateVersionsAudioHLSRevocation(t *testing.T) {
	fixture := newAlternatePlaybackFixture(t, false, "https://fixture.invalid/main.mp4", "https://fixture.invalid/c.mkv", "https://fixture.invalid/u.webm")
	id := strconv.FormatInt(fixture.movie.ID, 10)
	cID := alternateMediaSourceID(fixture.paths["C"])
	output := t.TempDir()
	writeFile(t, filepath.Join(output, "index.m3u8"), "#EXTM3U\nseg000000.m4s\n")
	writeFile(t, filepath.Join(output, "seg000000.m4s"), "alternate audio cache")
	done := make(chan struct{})
	close(done)
	fixture.app.mediaSessions = make(map[string]*audioSession)
	for name, sourceID := range map[string]string{"primary": "mediasource_" + id, "alternate": cID} {
		fixture.app.mediaSessions[name] = &audioSession{userID: fixture.app.db.UserID(), libraryID: fixture.movie.LibraryID, movieID: fixture.movie.ID, item: id, dir: output, mediaSourceID: sourceID, done: done}
		// The completed synthetic session owns no running process to cancel.
		fixture.app.mediaSessions[name].cancel = func() {}
	}
	// Discard synthetic output owners before application cleanup.
	t.Cleanup(func() {
		fixture.app.mediaMu.Lock()
		fixture.app.mediaSessions = nil
		fixture.app.mediaMu.Unlock()
	})
	for _, name := range []string{"primary", "alternate"} {
		response := accountRequest(fixture.app, http.MethodGet, "/Videos/"+id+"/hls/"+name+"/index.m3u8", "", "")
		if response.Code != http.StatusOK {
			t.Fatalf("active source audio cache %s: %d %s", name, response.Code, response.Body)
		}
	}
	if err := os.Remove(fixture.paths["C"]); err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(context.Background(), fixture.app.db, fixture.library); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]int{"primary": http.StatusOK, "alternate": http.StatusNotFound} {
		for _, file := range []string{"index.m3u8", "seg000000.m4s"} {
			response := accountRequest(fixture.app, http.MethodGet, "/Videos/"+id+"/hls/"+name+"/"+file, "", "")
			if response.Code != want {
				t.Fatalf("source removal audio cache %s/%s: %d want=%d %s", name, file, response.Code, want, response.Body)
			}
		}
	}
}

// TestAlternateVersionsProbeSelectedSource verifies explicit probes update only the selected source cache.
// t owns the authorized fixture, a real ffprobe process, origin request counters, and primary NFO assertions.
func TestAlternateVersionsProbeSelectedSource(t *testing.T) {
	program, err := probe.LookPath("")
	if err != nil {
		t.Skipf("ffprobe unavailable: %v", err)
	}
	var mainRequests, cRequests, uRequests atomic.Int32
	// w receives the real sample bytes, and r identifies the requested version and forwarded library headers.
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/main.mp4":
			mainRequests.Add(1)
		case "/c.mp4":
			cRequests.Add(1)
		case "/u.mp4":
			uRequests.Add(1)
		default:
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Referer") != "https://player.test/" {
			http.Error(w, "library header missing", http.StatusForbidden)
			return
		}
		http.ServeFile(w, r, filepath.Join("testdata", "probe-sample.mp4"))
	}))
	t.Cleanup(origin.Close)
	fixture := newAlternatePlaybackFixture(t, true, origin.URL+"/main.mp4", origin.URL+"/c.mp4", origin.URL+"/u.mp4")
	fixture.app.cfg.FFProbePath = program
	id := strconv.FormatInt(fixture.movie.ID, 10)
	endpoint := "/api/admin/items/" + id + "/probe"
	cID := alternateMediaSourceID(fixture.paths["C"])
	uID := alternateMediaSourceID(fixture.paths["U"])
	before, err := os.ReadFile(fixture.movie.NFOPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, request := range []struct {
		endpoint, body, selectedPath, selectedURL string
	}{
		{endpoint + "?MediaSourceId=" + cID, "", fixture.paths["C"], origin.URL + "/c.mp4"},
		{endpoint, `{"MediaSourceId":"` + uID + `"}`, fixture.paths["U"], origin.URL + "/u.mp4"},
	} {
		response := accountRequest(fixture.app, http.MethodPost, request.endpoint, fixture.token, request.body)
		var result struct {
			Info struct {
				Video struct{ Width int }
			}
			Files []struct{ Kind, Path string }
		}
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || response.Code != http.StatusOK {
			t.Fatalf("selected source probe: %d %s err=%v", response.Code, response.Body, err)
		}
		if len(result.Files) != 1 || result.Files[0].Kind != "alternate" || result.Files[0].Path != request.selectedPath || result.Info.Video.Width != 320 {
			t.Fatalf("probe selected another source or omitted its information: %+v", result)
		}
		if _, ok := loadMediaInfo(request.selectedPath, request.selectedURL); !ok {
			t.Fatalf("selected source probe cache missing: %s", request.selectedPath)
		}
		after, err := os.ReadFile(fixture.movie.NFOPath)
		if err != nil || string(after) != string(before) {
			t.Fatalf("alternate source probe changed primary NFO: err=%v before=%s after=%s", err, before, after)
		}
	}
	if mainRequests.Load() != 0 || cRequests.Load() == 0 || uRequests.Load() == 0 {
		t.Fatalf("probe fetched wrong source: main=%d C=%d U=%d", mainRequests.Load(), cRequests.Load(), uRequests.Load())
	}
	if _, err := os.Stat(mediaInfoPath(fixture.paths["main"])); !os.IsNotExist(err) {
		t.Fatalf("alternate source probe wrote primary cache: %v", err)
	}
	cacheWriteBlocker := mediaInfoPath(fixture.paths["C"]) + ".tmp"
	if err := os.Mkdir(cacheWriteBlocker, 0o755); err != nil {
		t.Fatal(err)
	}
	response := accountRequest(fixture.app, http.MethodPost, endpoint+"?MediaSourceId="+cID, fixture.token, "")
	if response.Code != http.StatusBadGateway || !strings.Contains(response.Body.String(), "写入 mediainfo.json 失败") {
		t.Fatalf("alternate cache failure reported as success: %d %s", response.Code, response.Body)
	}
	other := store.Movie{LibraryID: fixture.movie.LibraryID, SourcePath: filepath.Join(fixture.library.Path, "other.strm"), Title: "Other", Status: "success", NFOPath: fixture.movie.NFOPath}
	other.ID, err = fixture.app.db.UpsertMovie(other, 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, request := range []struct {
		endpoint, body string
		want           int
	}{
		{endpoint + "?MediaSourceId=foreign", "", http.StatusNotFound},
		{"/api/admin/items/" + strconv.FormatInt(other.ID, 10) + "/probe?MediaSourceId=" + cID, "", http.StatusNotFound},
		{endpoint + "?MediaSourceId=" + cID, `{"MediaSourceId":"` + uID + `"}`, http.StatusBadRequest},
	} {
		response := accountRequest(fixture.app, http.MethodPost, request.endpoint, fixture.token, request.body)
		if response.Code != request.want {
			t.Fatalf("invalid probe source selection: %d want=%d %s", response.Code, request.want, response.Body)
		}
	}
}

// TestTelevisionVersionProbeKeepsSelectedEpisodeTargets verifies selected TV sources retain their own CD targets.
// t owns the TV fixture, local media origin, and checks both the selected episode NFO and its part cache.
func TestTelevisionVersionProbeKeepsSelectedEpisodeTargets(t *testing.T) {
	ffprobe, err := probe.LookPath("")
	if err != nil {
		t.Skipf("ffprobe unavailable: %v", err)
	}
	var mainRequests, selectedRequests, partRequests atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/main.mp4":
			mainRequests.Add(1)
		case "/selected.mp4":
			selectedRequests.Add(1)
		case "/selected-part.mp4":
			partRequests.Add(1)
		default:
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, filepath.Join("testdata", "probe-sample.mp4"))
	}))
	t.Cleanup(origin.Close)
	app, token := librarySettingsApp(t)
	app.cfg.FFProbePath = ffprobe
	root := t.TempDir()
	show := filepath.Join(root, "Show")
	season := filepath.Join(show, "Season 1")
	if err := os.MkdirAll(season, 0o755); err != nil {
		t.Fatal(err)
	}
	mainPath := filepath.Join(season, "Show.S01E01.1080p.strm")
	secondVersionPath := filepath.Join(season, "Show - S01E01 - Pilot.strm")
	writeFile(t, mainPath, origin.URL+"/main.mp4")
	writeFile(t, secondVersionPath, origin.URL+"/selected.mp4")
	for _, path := range []string{mainPath, secondVersionPath} {
		writeFile(t, strings.TrimSuffix(path, ".strm")+".nfo", `<episodedetails><title>Pilot</title><season>1</season><episode>1</episode></episodedetails>`)
	}
	library, err := app.db.AddLibrary("TV", root, store.LibraryTVShows)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := scanner.Scan(context.Background(), app.db, library); err != nil || result.Added != 2 {
		t.Fatalf("scan TV versions: result=%+v err=%v", result, err)
	}
	episodes, err := app.db.TVEpisodes(library.ID, show)
	if err != nil || len(episodes) != 1 {
		t.Fatalf("episode anchor: %+v err=%v", episodes, err)
	}
	versions, err := app.db.TVEpisodeVersions(episodes[0].ID)
	if err != nil || len(versions) != 2 {
		t.Fatalf("episode versions: %+v err=%v", versions, err)
	}
	selected := versions[1]
	selectedPath := selected.SourcePath
	selectedOriginPath, anchorOriginPath := "/main.mp4", "/selected.mp4"
	if selectedPath != mainPath {
		selectedOriginPath, anchorOriginPath = anchorOriginPath, selectedOriginPath
	}
	partPath := strings.TrimSuffix(selectedPath, ".strm") + "-CD2.strm"
	writeFile(t, partPath, origin.URL+"/selected-part.mp4")
	selected.AdditionalParts = []string{partPath}
	selected.ID, err = app.db.UpsertMovie(selected, 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	anchorNFO, err := os.ReadFile(episodes[0].NFOPath)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := "/api/admin/items/" + strconv.FormatInt(episodes[0].ID, 10) + "/probe?MediaSourceId=mediasource_" + strconv.FormatInt(selected.ID, 10)
	response := accountRequest(app, http.MethodPost, endpoint, token, "")
	var result struct {
		Files []struct{ Kind, Path string }
		Info  struct {
			Video struct{ Width int }
		}
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || response.Code != http.StatusOK {
		t.Fatalf("TV source probe: %d %s err=%v", response.Code, response.Body, err)
	}
	if len(result.Files) != 2 || result.Files[0].Kind != "primary" || result.Files[0].Path != selectedPath || result.Files[1].Kind != "part" || result.Files[1].Path != partPath || result.Info.Video.Width != 320 {
		t.Fatalf("selected TV source lost its own probe targets: %+v", result)
	}
	selectedNFO, err := os.ReadFile(selected.NFOPath)
	if err != nil || !strings.Contains(string(selectedNFO), "<width>320</width>") {
		t.Fatalf("selected TV primary NFO not updated: err=%v nfo=%s", err, selectedNFO)
	}
	anchorAfter, err := os.ReadFile(episodes[0].NFOPath)
	if err != nil || string(anchorAfter) != string(anchorNFO) {
		t.Fatalf("selected TV probe changed anchor NFO: err=%v", err)
	}
	selectedSourceRequests, anchorSourceRequests := selectedRequests.Load(), mainRequests.Load()
	if selectedOriginPath == "/main.mp4" {
		selectedSourceRequests, anchorSourceRequests = mainRequests.Load(), selectedRequests.Load()
	}
	if selectedSourceRequests == 0 || anchorSourceRequests != 0 || partRequests.Load() == 0 {
		t.Fatalf("probe fetched wrong TV sources: selected_url=%s anchor_url=%s main=%d selected=%d part=%d", selectedOriginPath, anchorOriginPath, mainRequests.Load(), selectedRequests.Load(), partRequests.Load())
	}
	if _, ok := loadMediaInfo(partPath, origin.URL+"/selected-part.mp4"); !ok {
		t.Fatal("selected TV CD part cache missing")
	}
}

// TestTelevisionItemMediaSourcesIgnoreMovieAlternateVersionData preserves TV-specific episode grouping.
// t owns the TV library and verifies stale movie alternate fields do not leak into episode responses.
func TestTelevisionItemMediaSourcesIgnoreMovieAlternateVersionData(t *testing.T) {
	app, token := librarySettingsApp(t)
	root := t.TempDir()
	library, err := app.db.AddLibrary("TV", root, store.LibraryTVShows)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "S01E01.strm")
	writeFile(t, path, "https://fixture.invalid/episode.mp4")
	movie := store.Movie{LibraryID: library.ID, SourcePath: path, Title: "Episode", Status: "success", Television: &store.Television{SeriesPath: root, Title: "Show", Season: 1, Episode: 1}, AlternateVersions: []store.AlternateVersion{{Name: "Ignored", Path: filepath.Join(root, "other.strm"), Container: "mkv"}}}
	movie.ID, err = app.db.UpsertMovie(movie, 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	response := accountRequest(app, http.MethodGet, "/Items/"+strconv.FormatInt(movie.ID, 10), token, "")
	var item alternateItemView
	if err := json.Unmarshal(response.Body.Bytes(), &item); err != nil || response.Code != http.StatusOK || len(item.Sources) != 1 {
		t.Fatalf("TV item exposed movie alternate data: %d %+v %v", response.Code, item, err)
	}
}
