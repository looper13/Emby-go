package server

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
)

// TestLibraryAutoScrapeSettingsRoundTrip verifies the default and persisted per-library automatic scrape setting.
func TestLibraryAutoScrapeSettingsRoundTrip(t *testing.T) {
	app, token := librarySettingsApp(t)
	library, err := app.db.AddLibrary("test", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/admin/libraries/" + strconv.FormatInt(library.ID, 10) + "/auto-scrape"
	get := func() map[string]any {
		t.Helper()
		response := accountRequest(app, http.MethodGet, path, token, "")
		if response.Code != http.StatusOK {
			t.Fatalf("GET setting = %d: %s", response.Code, response.Body)
		}
		var result map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	if value := get()["enabled"]; value != false {
		t.Fatalf("default enabled = %v", value)
	}
	body := librarySettingsJSON(t, map[string]any{"enabled": true})
	response := accountRequest(app, http.MethodPut, path, token, body)
	if response.Code != http.StatusOK {
		t.Fatalf("PUT setting = %d: %s", response.Code, response.Body)
	}
	if value := get()["enabled"]; value != true {
		t.Fatalf("saved enabled = %v", value)
	}
}
