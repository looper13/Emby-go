package server

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"emby-go/internal/bif"
)

// TestBIFSidecarRouteServesGeneratedFrames verifies that a generated sidecar is
// discoverable through the ordinary Emby video route and thumbnail metadata.
func TestBIFSidecarRouteServesGeneratedFrames(t *testing.T) {
	root := t.TempDir()
	strm := filepath.Join(root, "film.strm")
	nfoPath := filepath.Join(root, "film.nfo")
	writeFile(t, strm, "https://media.example/film.mp4\n")
	writeFile(t, nfoPath, "<movie><title>Film</title></movie>")
	app, ts, token := newProbeTestApp(t, root)
	id, err := app.db.MovieIDByPath(strm)
	if err != nil {
		t.Fatal(err)
	}
	still := filepath.Join(root, "still.jpg")
	file, err := os.Create(still)
	if err != nil {
		t.Fatal(err)
	}
	frame := image.NewRGBA(image.Rect(0, 0, 8, 4))
	for y := 0; y < frame.Bounds().Dy(); y++ {
		for x := 0; x < frame.Bounds().Dx(); x++ {
			frame.Set(x, y, color.RGBA{R: 20, G: 80, B: 140, A: 255})
		}
	}
	if err := jpeg.Encode(file, frame, &jpeg.Options{Quality: 80}); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	destination := bif.SidecarPath(nfoPath)
	if err := bif.Generate(context.Background(), []string{still}, destination); err != nil {
		t.Fatal(err)
	}
	expected, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}

	request, err := http.NewRequest(http.MethodGet, ts.URL+"/Videos/"+strconv.FormatInt(id, 10)+"/index.bif", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("X-Emby-Token", token)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(response.Body)
	response.Body.Close()
	if readErr != nil || response.StatusCode != http.StatusOK || !bytes.Equal(body, expected) {
		t.Fatalf("BIF GET status=%d read=%v bytes=%d want=%d", response.StatusCode, readErr, len(body), len(expected))
	}
	headRequest, err := http.NewRequest(http.MethodHead, ts.URL+"/Videos/"+strconv.FormatInt(id, 10)+"/index.bif", nil)
	if err != nil {
		t.Fatal(err)
	}
	headRequest.Header.Set("X-Emby-Token", token)
	headResponse, err := http.DefaultClient.Do(headRequest)
	if err != nil {
		t.Fatal(err)
	}
	headBody, readErr := io.ReadAll(headResponse.Body)
	headResponse.Body.Close()
	if readErr != nil || headResponse.StatusCode != http.StatusOK || len(headBody) != 0 || headResponse.ContentLength != int64(len(expected)) {
		t.Fatalf("BIF HEAD status=%d read=%v body=%d length=%d want=%d", headResponse.StatusCode, readErr, len(headBody), headResponse.ContentLength, len(expected))
	}

	thumbnailRequest, err := http.NewRequest(http.MethodGet, ts.URL+"/Items/"+strconv.FormatInt(id, 10)+"/ThumbnailSet", nil)
	if err != nil {
		t.Fatal(err)
	}
	thumbnailRequest.Header.Set("X-Emby-Token", token)
	thumbnailResponse, err := http.DefaultClient.Do(thumbnailRequest)
	if err != nil {
		t.Fatal(err)
	}
	defer thumbnailResponse.Body.Close()
	var payload struct {
		AspectRatio float64
		Thumbnails  []map[string]any
	}
	if err := json.NewDecoder(thumbnailResponse.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if thumbnailResponse.StatusCode != http.StatusOK || len(payload.Thumbnails) != 1 || payload.AspectRatio <= 0 {
		t.Fatalf("thumbnail set status=%d payload=%+v", thumbnailResponse.StatusCode, payload)
	}
}
