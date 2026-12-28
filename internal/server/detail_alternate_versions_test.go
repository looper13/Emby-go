package server

import (
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"testing"
)

// TestAlternateMovieDetailListsSourceIdentityAndAvailability verifies same-ID version choices on the detail route.
// t owns the temporary scanned fixture and its authorized request assertions.
func TestAlternateMovieDetailListsSourceIdentityAndAvailability(t *testing.T) {
	fixture := newAlternatePlaybackFixture(t, false, "https://fixture.invalid/main.mp4", "https://fixture.invalid/c.mkv", "https://fixture.invalid/u.webm")
	writeFile(t, fixture.paths["main"], "not a media URL")
	writeFile(t, fixture.paths["U"], "ftp://fixture.invalid/u.webm")

	// detailVersion captures only the selection and availability contract under test.
	type detailVersion struct {
		ID            int64  `json:"id"`
		MediaSourceID string `json:"media_source_id"`
		Name          string `json:"name"`
		Container     string `json:"container"`
		Playable      bool   `json:"playable"`
	}
	var response struct {
		Playable bool            `json:"playable"`
		Versions []detailVersion `json:"versions"`
	}
	endpoint := "/api/admin/items/" + strconv.FormatInt(fixture.movie.ID, 10) + "/detail"
	request := accountRequest(fixture.app, http.MethodGet, endpoint, fixture.token, "")
	if request.Code != http.StatusOK {
		t.Fatalf("detail request: %d %s", request.Code, request.Body.String())
	}
	if err := json.Unmarshal(request.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if !response.Playable || len(response.Versions) != 3 {
		t.Fatalf("detail should remain playable through its available alternate: %+v", response)
	}
	want := map[string]bool{
		"mediasource_" + strconv.FormatInt(fixture.movie.ID, 10): false,
		alternateMediaSourceID(fixture.paths["C"]):               true,
		alternateMediaSourceID(fixture.paths["U"]):               false,
	}
	for _, version := range response.Versions {
		playable, exists := want[version.MediaSourceID]
		if !exists || version.ID != fixture.movie.ID || version.Playable != playable {
			t.Errorf("unexpected version: %+v", version)
			continue
		}
		if version.Name == "" {
			t.Errorf("source display name is empty: %+v", version)
		}
		if version.MediaSourceID == alternateMediaSourceID(fixture.paths["C"]) && version.Container != "mkv" {
			t.Errorf("alternate has incorrect current container: %+v", version)
		}
		delete(want, version.MediaSourceID)
	}
	if len(want) != 0 {
		t.Errorf("missing version source identities: %v", want)
	}

	// A removed alternate remains disabled in the indexed inventory until the next scan.
	if err := os.Remove(fixture.paths["U"]); err != nil {
		t.Fatal(err)
	}
	writeFile(t, fixture.paths["C"], "https://fixture.invalid/c.m3u8")
	request = accountRequest(fixture.app, http.MethodGet, endpoint, fixture.token, "")
	if request.Code != http.StatusOK {
		t.Fatalf("detail after source changes: %d %s", request.Code, request.Body.String())
	}
	if err := json.Unmarshal(request.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if !response.Playable || len(response.Versions) != 3 {
		t.Fatalf("missing source changed version inventory: %+v", response)
	}
	for _, version := range response.Versions {
		if version.MediaSourceID == alternateMediaSourceID(fixture.paths["U"]) && version.Playable {
			t.Errorf("removed alternate remains playable: %+v", version)
		}
		if version.MediaSourceID == alternateMediaSourceID(fixture.paths["C"]) && version.Container != "m3u8" {
			t.Errorf("detail retained a stale source container: %+v", version)
		}
	}
}
