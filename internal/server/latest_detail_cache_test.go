package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"emby-go/internal/store"
)

// TestLatestAndSuggestionsCacheHitAndUserDataInvalidation checks cache reuse and favorite refresh.
func TestLatestAndSuggestionsCacheHitAndUserDataInvalidation(t *testing.T) {
	app := accountApp(t)
	token := accountLogin(t, app)
	root := t.TempDir()
	lib, err := app.db.AddLibrary("Movies", root)
	if err != nil {
		t.Fatal(err)
	}
	id, err := app.db.UpsertMovie(store.Movie{LibraryID: lib.ID, SourcePath: filepath.Join(root, "a.strm"), Title: "A", Status: "success"}, 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	latest := "/emby/Users/1/Items/Latest?Limit=10"
	suggestions := "/emby/Users/1/Suggestions?Limit=10"
	for _, path := range []string{latest, latest} {
		if response := accountRequest(app, http.MethodGet, path, token, ""); response.Code != http.StatusOK {
			t.Fatalf("Latest returned %d", response.Code)
		}
	}
	if app.cache.Stats()["latest"].Hits == 0 {
		t.Fatal("Latest cache was not hit")
	}
	for _, path := range []string{suggestions, suggestions} {
		if response := accountRequest(app, http.MethodGet, path, token, ""); response.Code != http.StatusOK {
			t.Fatalf("Suggestions returned %d", response.Code)
		}
	}
	if app.cache.Stats()["suggestions"].Hits == 0 {
		t.Fatal("Suggestions cache was not hit")
	}
	response := accountRequest(app, http.MethodPost, fmt.Sprintf("/emby/Users/1/FavoriteItems/%d", id), token, "")
	if response.Code < 200 || response.Code >= 300 {
		t.Fatalf("favorite returned %d", response.Code)
	}
	for _, check := range []struct {
		path    string
		wrapped bool
	}{{latest, false}, {suggestions, true}} {
		response = accountRequest(app, http.MethodGet, check.path, token, "")
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d", check.path, response.Code)
		}
		var items []struct{ UserData struct{ IsFavorite bool } }
		if check.wrapped {
			var result struct {
				Items []struct{ UserData struct{ IsFavorite bool } }
			}
			if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			items = result.Items
		} else if err := json.Unmarshal(response.Body.Bytes(), &items); err != nil {
			t.Fatal(err)
		}
		if len(items) == 0 || !items[0].UserData.IsFavorite {
			t.Fatalf("favorite missing from %s", check.path)
		}
	}
}

// TestDetailItemCacheAndMultipartTracks checks detail reuse and part subtitle discovery.
func TestDetailItemCacheAndMultipartTracks(t *testing.T) {
	app := accountApp(t)
	token := accountLogin(t, app)
	root := t.TempDir()
	lib, err := app.db.AddLibrary("Movies", root)
	if err != nil {
		t.Fatal(err)
	}
	primary, part := filepath.Join(root, "a.strm"), filepath.Join(root, "a-cd2.strm")
	writeFile(t, primary, "https://media.example/a.mp4")
	writeFile(t, part, "https://media.example/a-cd2.mp4")
	writeFile(t, filepath.Join(root, "a-cd2.zh.srt"), "1\n00:00:01,000 --> 00:00:02,000\nSubtitle\n")
	id, err := app.db.UpsertMovie(store.Movie{LibraryID: lib.ID, SourcePath: primary, AdditionalParts: []string{part}, Title: "A", Status: "success"}, 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	detail := fmt.Sprintf("/emby/Items/%d", id)
	for range 2 {
		if response := accountRequest(app, http.MethodGet, detail, token, ""); response.Code != http.StatusOK {
			t.Fatalf("detail returned %d", response.Code)
		}
	}
	if app.cache.Stats()["item"].Hits == 0 {
		t.Fatal("detail cache was not hit")
	}
	response := accountRequest(app, http.MethodGet, fmt.Sprintf("/emby/Items/part-%d-2", id), token, "")
	if response.Code != http.StatusOK {
		t.Fatalf("part detail returned %d: %s", response.Code, response.Body.String())
	}
	var item struct{ MediaStreams []struct{ Type string } }
	if err := json.Unmarshal(response.Body.Bytes(), &item); err != nil {
		t.Fatal(err)
	}
	for _, stream := range item.MediaStreams {
		if stream.Type == "Subtitle" {
			return
		}
	}
	t.Fatal("part detail did not discover a subtitle stream")
}
