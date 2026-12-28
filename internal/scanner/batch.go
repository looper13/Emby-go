package scanner

import (
	"errors"
	"fmt"
	"time"

	"emby-go/internal/store"
)

const scanBatchSize = 100

type scanBatch struct {
	store        *store.Store
	perf         *scanPerformance
	result       Result
	entries      []store.ScannedMovie
	pending      Result
	pendingSince time.Time
	reachedIndex bool
}

func newScanBatch(database *store.Store, performance *scanPerformance) *scanBatch {
	return &scanBatch{store: database, perf: performance, entries: make([]store.ScannedMovie, 0, scanBatchSize)}
}

func (batch *scanBatch) add(entry store.ScannedMovie, outcome Result) error {
	if len(batch.entries) == 0 {
		batch.pendingSince = time.Now()
	}
	batch.entries = append(batch.entries, entry)
	batch.pending.add(outcome)
	if len(batch.entries) >= scanBatchSize || time.Since(batch.pendingSince) >= 500*time.Millisecond {
		return batch.flush()
	}
	return nil
}

// flush commits the prepared movies and publishes counters only after the transaction succeeds.
// It has no parameters and returns any store write error, leaving failed entries eligible for a later scan.
func (batch *scanBatch) flush() error {
	if len(batch.entries) == 0 {
		return nil
	}
	stats, err := batch.store.SaveScannedMoviesWithStats(batch.entries)
	batch.perf.addWrite(stats, len(batch.entries), err)
	if err == nil {
		batch.result.add(batch.pending)
		batch.result.Deleted += stats.AlternateRowsDeleted
	} else {
		err = fmt.Errorf("写入扫描批次失败（%d 个条目，首条 %s，末条 %s）: %w", len(batch.entries),
			batch.entries[0].Movie.SourcePath, batch.entries[len(batch.entries)-1].Movie.SourcePath, err)
	}
	clear(batch.entries)
	batch.entries = batch.entries[:0]
	batch.pending = Result{}
	return err
}

func (batch *scanBatch) publish(libraryID int64, err error) error {
	changed := batch.result.Added+batch.result.Updated+batch.result.Deleted > 0
	if changed || (batch.reachedIndex && err != nil) {
		started := time.Now()
		err = errors.Join(err, batch.store.BumpVersion(libraryID))
		if changed {
			batch.store.OptimizeSearchIndexes()
		}
		batch.perf.version = time.Since(started)
	}
	batch.perf.finish(batch.result, err)
	return err
}
