package store

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestSearchFTSTrigramMaintenance verifies trigram candidates, exact LIKE
// filtering, and trigger maintenance across insert, update, and delete.
func TestSearchFTSTrigramMaintenance(t *testing.T) {
	s, libID := newFeatureStore(t)
	defer s.Close()
	now := time.Unix(1700000000, 0)
	basePath := t.TempDir()
	insert := func(movie Movie) int64 {
		t.Helper()
		id, err := s.UpsertMovie(movie, 0, now)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	matrixID := insert(Movie{LibraryID: libID, SourcePath: basePath + "/matrix.strm", Status: "success", Title: "The Matrix", OriginalTitle: "MATRIX", Number: "SSIS-123"})
	chinaID := insert(Movie{LibraryID: libID, SourcePath: basePath + "/china.strm", Status: "success", Title: "星际穿越"})
	tvID := insert(Movie{LibraryID: libID, SourcePath: basePath + "/tv.strm", Status: "success", Title: "Episode 1", Television: &Television{Title: "进击的巨人"}})
	specialID := insert(Movie{LibraryID: libID, SourcePath: basePath + "/special.strm", Status: "success", Title: "A" + string('"') + "B_100%"})

	search := func(term string) []Movie {
		t.Helper()
		movies, _, err := s.SearchAdmin(AdminQuery{LibraryID: libID, Term: term, Limit: 20, SortBy: "title"})
		if err != nil {
			t.Fatal(err)
		}
		return movies
	}
	contains := func(term string, id int64) bool {
		for _, movie := range search(term) {
			if movie.ID == id {
				return true
			}
		}
		return false
	}
	if !contains("matrix", matrixID) || !contains("SSIS-123", matrixID) || !contains("际穿越", chinaID) {
		t.Fatal("trigram search missed an English, number, or Chinese substring")
	}
	if !contains("星际", chinaID) {
		t.Fatal("short Chinese LIKE search missed its movie")
	}
	if !contains("A"+string('"'), specialID) || !contains("100%", specialID) {
		t.Fatal("special-character LIKE search missed its movie")
	}
	if !contains("巨人", tvID) {
		t.Fatal("television title was not indexed")
	}

	updated := Movie{ID: matrixID, LibraryID: libID, SourcePath: basePath + "/matrix.strm", Status: "success", Title: "Updated Feature", Number: "NEW-456", Television: &Television{Title: "更新剧集"}}
	if _, err := s.UpsertMovie(updated, 0, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if contains("matrix", matrixID) || !contains("NEW-456", matrixID) || !contains("更新剧集", matrixID) {
		t.Fatal("updated FTS fields were not maintained")
	}
	if err := s.DeleteMovie(matrixID); err != nil {
		t.Fatal(err)
	}
	if contains("NEW-456", matrixID) || contains("更新剧集", matrixID) {
		t.Fatal("deleted movie remained in FTS search")
	}
}

// TestSearchFTSQueryPlanUsesVirtualTable verifies that a three-rune term
// exposes the trigram virtual table to SQLite's query planner.
func TestSearchFTSQueryPlanUsesVirtualTable(t *testing.T) {
	s, libID := newFeatureStore(t)
	defer s.Close()
	if _, err := s.UpsertMovie(Movie{LibraryID: libID, SourcePath: t.TempDir() + "/plan.strm", Status: "success", Title: "searchable"}, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	rows, err := s.db.Query("EXPLAIN QUERY PLAN SELECT id FROM movies WHERE movies.id IN (SELECT rowid FROM movies_search_fts WHERE movies_search_fts MATCH ?) AND (title LIKE ? OR original_title LIKE ? OR number LIKE ? OR (COALESCE(television,'') <> '' AND json_extract(television,'$.title') LIKE ?))", string('"')+"search"+string('"'), "%search%", "%search%", "%search%", "%search%")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, detail int
		var text string
		if err := rows.Scan(&id, &parent, &detail, &text); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, text)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ToLower(fmt.Sprint(plan)), "movies_search_fts") {
		t.Fatalf("query plan did not mention FTS5 virtual table: %v", plan)
	}
}
