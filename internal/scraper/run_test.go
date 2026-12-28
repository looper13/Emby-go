package scraper

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"emby-go/internal/store"
)

// TestRunUsesExplicitMovieIDs confirms scan discovery can scrape only newly indexed movies.
func TestRunUsesExplicitMovieIDs(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "scraper.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	library, err := database.AddLibrary("library", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, name := range []string{"first", "second", "third"} {
		id, err := database.UpsertMovie(store.Movie{
			LibraryID: library.ID, SourcePath: filepath.Join(library.Path, name+".strm"),
			Status: "pending", Number: name,
		}, 0, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	config := DefaultConfig()
	config.BaseURL = "https://metatube.example"
	config.Token = "test-token"
	scraper := New(config, database)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	progress, err := scraper.Run(ctx, RunOptions{MovieIDs: []int64{ids[2], ids[0]}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run error = %v, want canceled after candidate selection", err)
	}
	if progress.Total != 2 {
		t.Fatalf("selected candidates = %d, want only two explicit IDs", progress.Total)
	}
}
