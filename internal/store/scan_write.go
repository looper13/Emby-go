package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// ScannedMovie carries one prepared movie and its scan-owned source membership into an atomic batch.
type ScannedMovie struct {
	Movie       Movie
	Size        int64
	ModTime     time.Time
	Actors      []ActorRef
	Fingerprint string
	// SyncAlternateVersions replaces the primary movie's same-directory STRM list during this scan write.
	SyncAlternateVersions bool
	// AlternateVersionPaths lists current sibling candidates; only playable versions can replace old standalone rows.
	AlternateVersionPaths []string
}

// SaveScannedMovies atomically saves the prepared movies, actor relations and fingerprints.
// movies contains scan records, with an empty slice making no changes.
// It returns any validation or database error and rolls back the batch on failure.
func (database *Store) SaveScannedMovies(movies []ScannedMovie) error {
	_, err := database.SaveScannedMoviesWithStats(movies)
	return err
}

// ScanWriteStats measures wall time, including any connection/lock waits inside
// database calls. Begin and the first upsert cannot identify lock waits alone.
type ScanWriteStats struct {
	Total, Begin, Prepare, Movie, Actors, Features, Fingerprint, Commit time.Duration
	// AlternateRowsDeleted counts standalone version rows removed by the committed transaction.
	AlternateRowsDeleted int
}

// SaveScannedMoviesWithStats saves movies as one transaction and measures database stages.
// movies contains scan records, including optional same-directory alternate reconciliation.
// It returns timing and committed deletion counts together with any validation or database error.
func (database *Store) SaveScannedMoviesWithStats(movies []ScannedMovie) (stats ScanWriteStats, err error) {
	if len(movies) == 0 {
		return stats, nil
	}
	checked := map[int64]bool{}
	for _, entry := range movies {
		if !checked[entry.Movie.LibraryID] {
			if err := database.RequireDirectory(entry.Movie.LibraryID); err != nil {
				return stats, err
			}
			checked[entry.Movie.LibraryID] = true
		}
	}
	started := time.Now()
	// Record elapsed time on every exit and publish deletion counts only after commit.
	defer func() {
		stats.Total = time.Since(started)
		if err != nil {
			stats.AlternateRowsDeleted = 0
		}
	}()
	stage := time.Now()
	transaction, err := database.db.Begin()
	stats.Begin = time.Since(stage)
	if err != nil {
		return stats, err
	}
	defer transaction.Rollback()
	stage = time.Now()
	prepareStarted := stage
	preparing := true
	// Record partially completed preparation even if a statement fails.
	defer func() {
		if preparing {
			stats.Prepare = time.Since(prepareStarted)
		}
	}()
	upsert, err := transaction.Prepare(upsertMovieSQL)
	if err != nil {
		return stats, err
	}
	defer upsert.Close()
	fingerprint, err := transaction.Prepare(`INSERT INTO scan_fingerprints(movie_id, fingerprint) VALUES(?,?)
ON CONFLICT(movie_id) DO UPDATE SET fingerprint=excluded.fingerprint`)
	if err != nil {
		return stats, err
	}
	defer fingerprint.Close()
	actorUpsert, err := transaction.Prepare(`INSERT INTO actors(name,avatar_url,updated_at) VALUES(?,?,?)
 ON CONFLICT(name) DO UPDATE SET avatar_url=CASE WHEN excluded.avatar_url<>'' THEN excluded.avatar_url ELSE actors.avatar_url END, updated_at=excluded.updated_at`)
	if err != nil {
		return stats, err
	}
	defer actorUpsert.Close()
	actorInsert, err := transaction.Prepare("INSERT OR IGNORE INTO movie_actors(movie_id,actor_name) VALUES(?,?)")
	if err != nil {
		return stats, err
	}
	defer actorInsert.Close()
	actorDelete, err := transaction.Prepare("DELETE FROM movie_actors WHERE movie_id=?")
	if err != nil {
		return stats, err
	}
	defer actorDelete.Close()
	actorSelect, err := transaction.Prepare("SELECT actor_name FROM movie_actors WHERE movie_id=?")
	if err != nil {
		return stats, err
	}
	defer actorSelect.Close()
	features, err := prepareFeatureStatements(transaction)
	if err != nil {
		return stats, err
	}
	defer features.close()
	stats.Prepare = time.Since(stage)
	preparing = false
	ids := make([]int64, 0, len(movies))
	deletedAlternateIDs := make([]int64, 0)
	now := time.Now().UTC().Format(time.RFC3339)
	stage = time.Now()
	// A shared actor may occur in every movie. Preserve the last nonempty NFO
	// avatar in batch order, then write that actor once before inserting links.
	actors := make(map[string]string)
	for _, entry := range movies {
		for _, actor := range entry.Actors {
			name, avatar := strings.TrimSpace(actor.Name), strings.TrimSpace(actor.AvatarURL)
			if name == "" {
				continue
			}
			if _, exists := actors[name]; !exists || avatar != "" {
				actors[name] = avatar
			}
		}
	}
	for name, avatar := range actors {
		if _, err = actorUpsert.Exec(name, avatar, now); err != nil {
			stats.Actors += time.Since(stage)
			return stats, err
		}
	}
	stats.Actors += time.Since(stage)
	for _, entry := range movies {
		var movieID int64
		stage = time.Now()
		err = upsert.QueryRow(movieValues(entry.Movie, entry.Size, entry.ModTime, now)...).Scan(&movieID)
		stats.Movie += time.Since(stage)
		if err != nil {
			return stats, err
		}
		if entry.SyncAlternateVersions && entry.Movie.Television == nil {
			stage = time.Now()
			deleted, removedIDs, err := syncAlternateVersionsTx(transaction, entry.Movie.LibraryID, movieID, entry.AlternateVersionPaths, entry.Movie.AlternateVersions)
			stats.Movie += time.Since(stage)
			if err != nil {
				return stats, err
			}
			stats.AlternateRowsDeleted += deleted
			deletedAlternateIDs = append(deletedAlternateIDs, removedIDs...)
		} else if entry.Movie.Television != nil {
			// A source reclassified as an episode must not retain movie-only siblings.
			if _, err := transaction.Exec(`UPDATE movies SET alternate_versions='[]' WHERE id=? AND alternate_versions<>'[]'`, movieID); err != nil {
				return stats, err
			}
		}
		ids = append(ids, movieID)
		stage = time.Now()
		err = saveScanActors(movieID, entry.Actors, actorSelect, actorDelete, actorInsert)
		stats.Actors += time.Since(stage)
		if err != nil {
			return stats, err
		}
		stage = time.Now()
		err = features.save(movieID, movieFeatureValues(entry.Movie, entry.Actors))
		stats.Features += time.Since(stage)
		if err != nil {
			return stats, err
		}
		stage = time.Now()
		if entry.Fingerprint == "" {
			_, err = transaction.Exec("DELETE FROM scan_fingerprints WHERE movie_id=?", movieID)
		} else {
			_, err = fingerprint.Exec(movieID, entry.Fingerprint)
		}
		stats.Fingerprint += time.Since(stage)
		if err != nil {
			return stats, err
		}
	}
	stage = time.Now()
	err = transaction.Commit()
	stats.Commit = time.Since(stage)
	if err != nil {
		return stats, err
	}
	for index, id := range ids {
		database.movieLibraries.Store(id, movies[index].Movie.LibraryID)
		database.TouchMovie(id)
	}
	for _, id := range deletedAlternateIDs {
		database.movieLibraries.Delete(id)
		database.TouchMovie(id)
	}
	return stats, nil
}

// syncAlternateVersionsTx updates one primary movie's alternate list and removes unprotected indexed sibling rows atomically.
// tx is the active scan transaction, libraryID owns the primary, primaryID identifies its row, memberPaths lists current group files, and versions lists playable alternates.
// It returns the number and IDs of removed standalone sibling rows, or an error that rolls back the full scan batch.
func syncAlternateVersionsTx(tx *sql.Tx, libraryID, primaryID int64, memberPaths []string, versions []AlternateVersion) (int, []int64, error) {
	var primaryPath string
	if err := tx.QueryRow(`SELECT source_path FROM movies WHERE id=? AND library_id=?`, primaryID, libraryID).Scan(&primaryPath); err != nil {
		return 0, nil, err
	}
	memberSet := make(map[string]bool, len(memberPaths))
	for _, path := range memberPaths {
		if path != `` {
			memberSet[path] = true
		}
	}
	versionPaths := make(map[string]bool, len(versions))
	for _, version := range versions {
		if version.Path == `` || version.Path == primaryPath || filepath.Dir(version.Path) != filepath.Dir(primaryPath) || !memberSet[version.Path] || versionPaths[version.Path] {
			return 0, nil, fmt.Errorf("影片 %d 的备选来源路径无效: %q", primaryID, version.Path)
		}
		versionPaths[version.Path] = true
	}
	protected := make(map[string]bool)
	deletedIDs := make([]int64, 0)
	// Unreadable or unsupported candidates are absent from versions. Keep any old row
	// for those files so a failed source read cannot erase its indexed identity.
	for path := range versionPaths {
		var movieID, existingLibraryID int64
		var status string
		var hasUserData, hasDeletion, hasListFavorite int
		err := tx.QueryRow(`SELECT movies.id,movies.library_id,movies.status,
EXISTS (SELECT 1 FROM userdata WHERE userdata.movie_id=movies.id),
EXISTS (SELECT 1 FROM movie_deletions WHERE movie_deletions.movie_id=movies.id),
EXISTS (SELECT 1 FROM javdb_list_favorites WHERE javdb_list_favorites.movie_id=movies.id)
FROM movies WHERE movies.source_path=?`, path).Scan(&movieID, &existingLibraryID, &status, &hasUserData, &hasDeletion, &hasListFavorite)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return 0, nil, err
		}
		if movieID == primaryID {
			continue
		}
		if existingLibraryID != libraryID || status == "manual" || hasUserData != 0 || hasDeletion != 0 || hasListFavorite != 0 {
			protected[path] = true
			continue
		}
		if _, err := tx.Exec(`DELETE FROM movies WHERE id=?`, movieID); err != nil {
			return 0, nil, err
		}
		deletedIDs = append(deletedIDs, movieID)
	}
	filtered := make([]AlternateVersion, 0, len(versions))
	for _, version := range versions {
		if !protected[version.Path] {
			filtered = append(filtered, version)
		}
	}
	encoded, err := json.Marshal(filtered)
	if err != nil {
		return 0, nil, err
	}
	if _, err := tx.Exec(`UPDATE movies SET alternate_versions=? WHERE id=? AND library_id=?`, string(encoded), primaryID, libraryID); err != nil {
		return 0, nil, err
	}
	return len(deletedIDs), deletedIDs, nil
}

func saveScanActors(movieID int64, actors []ActorRef, selectNames, deleteNames, insert *sql.Stmt) error {
	next := make(map[string]bool, len(actors))
	for _, actor := range actors {
		if name := strings.TrimSpace(actor.Name); name != "" {
			next[name] = true
		}
	}
	rows, err := selectNames.Query(movieID)
	if err != nil {
		return err
	}
	existing := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		existing[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	same := len(next) == len(existing)
	for name := range next {
		if !existing[name] {
			same = false
			break
		}
	}
	if !same {
		if _, err := deleteNames.Exec(movieID); err != nil {
			return err
		}
		for name := range next {
			if _, err := insert.Exec(movieID, name); err != nil {
				return err
			}
		}
	}
	return nil
}
