package store

import (
	"database/sql"
	"log/slog"
)

// migrateSearchIndexes creates visible-list, feature, resume and FTS indexes and
// maintains the FTS5 trigger/table schema in one transaction. Existing databases
// are upgraded once via schema_migrations version 10 for the guarded update trigger.
// It returns any schema creation or migration error and rolls back on failure.
func (s *Store) migrateSearchIndexes() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Visible rows are the wall's default scope. Keep both whole-catalog and
	// library ordering available without indexing pending metadata four times.
	for _, query := range []string{
		`CREATE INDEX IF NOT EXISTS idx_movies_visible_title ON movies(title,id) WHERE status IN ('success','manual')`,
		`CREATE INDEX IF NOT EXISTS idx_movies_visible_library_title ON movies(library_id,title,id) WHERE status IN ('success','manual')`,
		`CREATE INDEX IF NOT EXISTS idx_movies_visible_created ON movies(id) WHERE status IN ('success','manual')`,
		`CREATE INDEX IF NOT EXISTS idx_movies_visible_library_created ON movies(library_id,id) WHERE status IN ('success','manual')`,
		// Sortable metadata columns follow the visible wall scope so year/rating/date
		// ordering can reuse index order instead of sorting every visible row.
		// Keep the idx_movies_visible_* prefix reserved for the four title/id indexes.
		`CREATE INDEX IF NOT EXISTS idx_movies_sort_year ON movies(year,id) WHERE status IN ('success','manual')`,
		`CREATE INDEX IF NOT EXISTS idx_movies_sort_rating ON movies(rating,id) WHERE status IN ('success','manual')`,
		`CREATE INDEX IF NOT EXISTS idx_movies_sort_premiered ON movies(premiered,id) WHERE status IN ('success','manual')`,
		// Keep case-insensitive wall filters indexed without changing the
		// case-sensitive features used for similarity scoring.
		`CREATE INDEX IF NOT EXISTS idx_movie_features_lookup_nocase ON movie_features(kind,value COLLATE NOCASE,movie_id)`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS movies_search_fts USING fts5(title, original_title, number, tv_title, tokenize='trigram')`,
		`CREATE TRIGGER IF NOT EXISTS movies_search_fts_after_insert AFTER INSERT ON movies BEGIN
			INSERT INTO movies_search_fts(rowid,title,original_title,number,tv_title)
			VALUES(NEW.id,COALESCE(NEW.title,''),COALESCE(NEW.original_title,''),COALESCE(NEW.number,''),CASE WHEN COALESCE(NEW.television,'')<>'' THEN COALESCE(json_extract(NEW.television,'$.title'),'') ELSE '' END);
		END`,
		`CREATE TRIGGER IF NOT EXISTS movies_search_fts_after_delete AFTER DELETE ON movies BEGIN
			DELETE FROM movies_search_fts WHERE rowid=OLD.id;
		END`,
		`CREATE TRIGGER IF NOT EXISTS movies_search_fts_after_update AFTER UPDATE OF title,original_title,number,television ON movies
			WHEN OLD.title IS NOT NEW.title OR OLD.original_title IS NOT NEW.original_title OR OLD.number IS NOT NEW.number OR OLD.television IS NOT NEW.television
			BEGIN
			DELETE FROM movies_search_fts WHERE rowid=OLD.id;
			INSERT INTO movies_search_fts(rowid,title,original_title,number,tv_title)
			VALUES(NEW.id,COALESCE(NEW.title,''),COALESCE(NEW.original_title,''),COALESCE(NEW.number,''),CASE WHEN COALESCE(NEW.television,'')<>'' THEN COALESCE(json_extract(NEW.television,'$.title'),'') ELSE '' END);
		END`,
	} {
		if _, err := tx.Exec(query); err != nil {
			return err
		}
	}
	// CREATE TRIGGER IF NOT EXISTS keeps the old trigger on existing databases.
	// Version 10 replaces it once in the same transaction so unchanged writes to
	// those columns no longer delete and reinsert unchanged FTS rows.
	var triggerGuardVersion int
	err = tx.QueryRow(`SELECT count(*) FROM schema_migrations WHERE version=10`).Scan(&triggerGuardVersion)
	if err != nil {
		return err
	}
	if triggerGuardVersion == 0 {
		// Lock the write schema before reading trigger definitions so concurrent
		// openers cannot race on DROP TRIGGER / CREATE TRIGGER.
		if _, err := tx.Exec(`UPDATE schema_migrations SET version=version`); err != nil {
			return err
		}
		if _, err := tx.Exec(`DROP TRIGGER IF EXISTS movies_search_fts_after_update`); err != nil {
			return err
		}
		if _, err := tx.Exec(`CREATE TRIGGER movies_search_fts_after_update AFTER UPDATE OF title,original_title,number,television ON movies
			WHEN OLD.title IS NOT NEW.title OR OLD.original_title IS NOT NEW.original_title OR OLD.number IS NOT NEW.number OR OLD.television IS NOT NEW.television
			BEGIN
			DELETE FROM movies_search_fts WHERE rowid=OLD.id;
			INSERT INTO movies_search_fts(rowid,title,original_title,number,tv_title)
			VALUES(NEW.id,COALESCE(NEW.title,''),COALESCE(NEW.original_title,''),COALESCE(NEW.number,''),CASE WHEN COALESCE(NEW.television,'')<>'' THEN COALESCE(json_extract(NEW.television,'$.title'),'') ELSE '' END);
		END`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO schema_migrations(version) VALUES(10)`); err != nil {
			return err
		}
	}
	var ftsVersion string
	err = tx.QueryRow(`SELECT value FROM kv WHERE key='search_fts:version'`).Scan(&ftsVersion)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if ftsVersion != "1" {
		if _, err := tx.Exec(`DELETE FROM movies_search_fts`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO movies_search_fts(rowid,title,original_title,number,tv_title)
			SELECT id,COALESCE(title,''),COALESCE(original_title,''),COALESCE(number,''),
			CASE WHEN COALESCE(television,'')<>'' THEN COALESCE(json_extract(television,'$.title'),'') ELSE '' END
			FROM movies`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO kv(key,value) VALUES('search_fts:version','1') ON CONFLICT(key) DO UPDATE SET value='1'`); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.OptimizeSearchIndexes()
	return nil
}

// OptimizeSearchIndexes refreshes planner statistics at startup and after scan
// jobs, not on list requests or playback updates. SQLite bounds the analysis
// and skips tables that do not need it.
func (s *Store) OptimizeSearchIndexes() {
	if _, err := s.db.Exec("PRAGMA optimize=0x10002"); err != nil {
		slog.Warn("更新查询索引统计失败", "error", err)
	}
}
