package store

import "time"

// playbackFlushInterval is the default window for merging continuous progress heartbeats.
const playbackFlushInterval = 10 * time.Second

// playbackKey identifies one user's progress for one movie.
type playbackKey struct {
	userID  int64
	movieID int64
}

// playbackPending contains the newest progress waiting for the next flush.
type playbackPending struct {
	positionTicks int64
	playCount     int64
	lastPlayedAt  string
	stoppedTicks  int64
}

// playbackState tracks the persisted frontier and an optional pending overlay.
type playbackState struct {
	pending               *playbackPending
	timer                 *time.Timer
	lastPersistedAt       time.Time
	lastPersistedPositive bool
}

// initPlaybackBuffer lazily initializes fields shared by all user views of a Store.
func (s *Store) initPlaybackBuffer() {
	if s.playbackStates == nil {
		s.playbackStates = make(map[playbackKey]*playbackState)
	}
	if s.playbackFlushInterval <= 0 {
		s.playbackFlushInterval = playbackFlushInterval
	}
}

// queuePlayback records a progress update and reports whether it handled SavePlayback.
func (s *Store) queuePlayback(id int64, positionTicks int64, playCount int64, lastPlayedAt string, stoppedTicks int64) (bool, error) {
	key := playbackKey{userID: s.UserID(), movieID: id}
	now := time.Now()
	s.playbackMu.Lock()
	s.initPlaybackBuffer()
	state := s.playbackStates[key]
	if state == nil {
		state = &playbackState{}
		s.playbackStates[key] = state
	}
	interval := s.playbackFlushInterval
	immediate := stoppedTicks >= 0 || positionTicks <= 0 || !state.lastPersistedPositive || now.Sub(state.lastPersistedAt) >= interval
	value := &playbackPending{positionTicks: positionTicks, playCount: playCount, lastPlayedAt: lastPlayedAt, stoppedTicks: stoppedTicks}
	if immediate {
		state.pending = nil
		if state.timer != nil {
			state.timer.Stop()
			state.timer = nil
		}
		s.playbackMu.Unlock()
		err := s.persistPlayback(key, value)
		if err == nil {
			s.playbackMu.Lock()
			state.lastPersistedAt = now
			state.lastPersistedPositive = positionTicks > 0
			s.playbackMu.Unlock()
			s.touchUserData(id)
		}
		return true, err
	}
	state.pending = value
	if state.timer == nil {
		delay := interval - now.Sub(state.lastPersistedAt)
		if delay <= 0 {
			delay = interval
		}
		state.timer = time.AfterFunc(delay, func() { s.flushPlaybackKey(key) })
	}
	s.playbackMu.Unlock()
	s.touchUserData(id)
	return true, nil
}

// persistPlayback writes one progress record with an existence guard for concurrently deleted movies.
func (s *Store) persistPlayback(key playbackKey, value *playbackPending) error {
	s.playbackWriteMu.Lock()
	defer s.playbackWriteMu.Unlock()
	_, err := s.db.Exec("INSERT INTO userdata(user_id,movie_id,position_ticks,play_count,last_played_at,last_stopped_ticks) "+
		"SELECT ?,?,?,?,?,? WHERE EXISTS (SELECT 1 FROM movies WHERE id=?) "+
		"ON CONFLICT(user_id,movie_id) DO UPDATE SET position_ticks=excluded.position_ticks,play_count=excluded.play_count,last_played_at=excluded.last_played_at,last_stopped_ticks=excluded.last_stopped_ticks",
		key.userID, key.movieID, value.positionTicks, value.playCount, value.lastPlayedAt, value.stoppedTicks, key.movieID)
	return err
}

// flushPlaybackKey removes and persists one pending progress record.
func (s *Store) flushPlaybackKey(key playbackKey) {
	s.playbackMu.Lock()
	s.initPlaybackBuffer()
	state := s.playbackStates[key]
	if state == nil || state.pending == nil {
		if state != nil {
			state.timer = nil
		}
		s.playbackMu.Unlock()
		return
	}
	value := *state.pending
	state.pending = nil
	state.timer = nil
	s.playbackMu.Unlock()
	if err := s.persistPlayback(key, &value); err != nil {
		return
	}
	s.playbackMu.Lock()
	state.lastPersistedAt = time.Now()
	state.lastPersistedPositive = value.positionTicks > 0
	s.playbackMu.Unlock()
}

// persistPlaybackBatch 在 playbackWriteMu 保护下用单个事务写入一批播放进度。
// values 为待落库的 key->progress 映射；存在性保护（EXISTS movies）与单条写入保持一致。
// 若批量执行中途出错则回滚整批，返回错误，由调用方负责恢复未落库的 pending 记录。
func (s *Store) persistPlaybackBatch(values map[playbackKey]playbackPending) error {
	if len(values) == 0 {
		return nil
	}
	s.playbackWriteMu.Lock()
	defer s.playbackWriteMu.Unlock()
	transaction, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer transaction.Rollback()
	statement, err := transaction.Prepare("INSERT INTO userdata(user_id,movie_id,position_ticks,play_count,last_played_at,last_stopped_ticks) " +
		"SELECT ?,?,?,?,?,? WHERE EXISTS (SELECT 1 FROM movies WHERE id=?) " +
		"ON CONFLICT(user_id,movie_id) DO UPDATE SET position_ticks=excluded.position_ticks,play_count=excluded.play_count,last_played_at=excluded.last_played_at,last_stopped_ticks=excluded.last_stopped_ticks")
	if err != nil {
		return err
	}
	defer statement.Close()
	for key, value := range values {
		if _, err := statement.Exec(key.userID, key.movieID, value.positionTicks, value.playCount, value.lastPlayedAt, value.stoppedTicks, key.movieID); err != nil {
			return err
		}
	}
	return transaction.Commit()
}

// FlushPlayback synchronously writes all pending progress records in one transaction
// and stops their timers. Frontier timestamps are updated only for keys with no newer
// pending value arriving during the batch. If the batch fails, pending values are
// restored so no progress is lost. Returns any database write error.
func (s *Store) FlushPlayback() error {
	s.playbackMu.Lock()
	s.initPlaybackBuffer()
	values := make(map[playbackKey]playbackPending)
	for key, state := range s.playbackStates {
		if state.timer != nil {
			state.timer.Stop()
			state.timer = nil
		}
		if state.pending != nil {
			values[key] = *state.pending
			state.pending = nil
		}
	}
	s.playbackMu.Unlock()
	if len(values) == 0 {
		return nil
	}
	if err := s.persistPlaybackBatch(values); err != nil {
		// 批量落库失败时把记录放回 pending（保留并发期间更新的更新值），不推进持久化 frontier。
		s.playbackMu.Lock()
		for key, value := range values {
			state := s.playbackStates[key]
			if state == nil {
				continue
			}
			if state.pending == nil {
				copyValue := value
				state.pending = &copyValue
			}
		}
		s.playbackMu.Unlock()
		return err
	}
	now := time.Now()
	s.playbackMu.Lock()
	for key, value := range values {
		state := s.playbackStates[key]
		if state == nil {
			continue
		}
		// 批量写期间若该 key 又产生了新的 pending 心跳，不推进 lastPersistedAt，
		// 使下一次心跳仍按原计划尽快落盘；lastPersistedPositive 对应本次实际写库值。
		if state.pending == nil {
			state.lastPersistedAt = now
		}
		state.lastPersistedPositive = value.positionTicks > 0
	}
	s.playbackMu.Unlock()
	return nil
}

// overlayPlayback applies a pending progress record over SQLite data for a movie.
func (s *Store) overlayPlayback(id int64, data UserData) (UserData, bool) {
	s.playbackMu.Lock()
	defer s.playbackMu.Unlock()
	state := s.playbackStates[playbackKey{userID: s.UserID(), movieID: id}]
	if state == nil || state.pending == nil {
		return data, false
	}
	value := state.pending
	data.PositionTicks = value.positionTicks
	data.PlayCount = value.playCount
	data.LastPlayedAt = value.lastPlayedAt
	data.StoppedTicks = value.stoppedTicks
	return data, true
}

// overlayPlaybackMap 将当前用户待落库的播放进度叠加到给定影片集合上。
// values 为影片 id -> UserData 的映射，ids 为要检查的影片 id 列表；只获取一次 playbackMu。
func (s *Store) overlayPlaybackMap(values map[int64]UserData, ids []int64) {
	if len(ids) == 0 {
		return
	}
	uid := s.UserID()
	s.playbackMu.Lock()
	defer s.playbackMu.Unlock()
	for _, id := range ids {
		state := s.playbackStates[playbackKey{userID: uid, movieID: id}]
		if state == nil || state.pending == nil {
			continue
		}
		value := state.pending
		data := values[id]
		data.PositionTicks = value.positionTicks
		data.PlayCount = value.playCount
		data.LastPlayedAt = value.lastPlayedAt
		data.StoppedTicks = value.stoppedTicks
		values[id] = data
	}
}

// flushPlaybackBeforeMutation makes user-data mutations observe all prior progress.
func (s *Store) flushPlaybackBeforeMutation(id int64) error {
	key := playbackKey{userID: s.UserID(), movieID: id}
	s.playbackMu.Lock()
	s.initPlaybackBuffer()
	state := s.playbackStates[key]
	if state == nil || state.pending == nil {
		s.playbackMu.Unlock()
		return nil
	}
	value := *state.pending
	state.pending = nil
	if state.timer != nil {
		state.timer.Stop()
		state.timer = nil
	}
	s.playbackMu.Unlock()
	if err := s.persistPlayback(key, &value); err != nil {
		return err
	}
	s.playbackMu.Lock()
	state.lastPersistedAt = time.Now()
	state.lastPersistedPositive = value.positionTicks > 0
	s.playbackMu.Unlock()
	return nil
}

// clearPlaybackUser removes buffered progress belonging to a deleted user.
func (s *Store) clearPlaybackUser(userID int64) {
	s.playbackMu.Lock()
	defer s.playbackMu.Unlock()
	for key, state := range s.playbackStates {
		if key.userID != userID {
			continue
		}
		if state.timer != nil {
			state.timer.Stop()
		}
		delete(s.playbackStates, key)
	}
}
