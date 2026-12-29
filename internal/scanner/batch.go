package scanner

import (
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"emby-go/internal/store"
)

const scanBatchSize = 100

// searchIndexOptimizeInterval 限制跨扫描批次执行 PRAGMA optimize 的最小间隔，
// 避免目录监听触发的频繁小批量扫描反复触发 SQLite 索引统计更新。
const searchIndexOptimizeInterval = 30 * time.Second

var lastSearchIndexOptimize atomic.Int64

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
			// PRAGMA optimize 只是查询规划提示，延迟最多 30 秒不影响查询正确性。
			now := time.Now()
			last := lastSearchIndexOptimize.Load()
			if now.Sub(time.Unix(0, last)) >= searchIndexOptimizeInterval && lastSearchIndexOptimize.CompareAndSwap(last, now.UnixNano()) {
				batch.store.OptimizeSearchIndexes()
			}
		}
		batch.perf.version = time.Since(started)
	}
	batch.perf.finish(batch.result, err)
	return err
}
