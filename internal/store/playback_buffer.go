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

// FlushPlayback synchronously writes all pending progress records and stops their timers.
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
	var firstErr error
	for key, value := range values {
		if err := s.persistPlayback(key, &value); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		s.playbackMu.Lock()
		state := s.playbackStates[key]
		state.lastPersistedAt = time.Now()
		state.lastPersistedPositive = value.positionTicks > 0
		s.playbackMu.Unlock()
	}
	return firstErr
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

// overlayPlaybackMap adds pending progress to every requested map entry.
func (s *Store) overlayPlaybackMap(values map[int64]UserData, ids []int64) {
	for _, id := range ids {
		if value, ok := s.overlayPlayback(id, values[id]); ok {
			values[id] = value
		}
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
