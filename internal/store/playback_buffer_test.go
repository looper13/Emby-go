package store

import (
	"testing"
)

// TestPlaybackBufferFrontierAndOverlay verifies immediate first persistence,
// in-memory read-through for merged heartbeats, and explicit flush boundaries.
func TestPlaybackBufferFrontierAndOverlay(t *testing.T) {
	s, libID := newFeatureStore(t)
	defer s.Close()
	id := upsertFixtureMovie(t, s, libID, Movie{
		LibraryID:  libID,
		SourcePath: t.TempDir() + "/buffer.strm",
		Title:      "Playback buffer",
		Status:     "success",
	})
	if err := s.SavePlayback(id, 100, 1, "first", -1); err != nil {
		t.Fatal(err)
	}
	assertStored := func(want int64) {
		t.Helper()
		var got int64
		if err := s.db.QueryRow("SELECT position_ticks FROM userdata WHERE user_id=? AND movie_id=?", s.UserID(), id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("stored position=%d want=%d", got, want)
		}
	}
	assertStored(100)
	for position := int64(110); position <= 200; position += 10 {
		if err := s.SavePlayback(id, position, 1, "heartbeat", -1); err != nil {
			t.Fatal(err)
		}
	}
	assertStored(100)
	data, err := s.Data(id)
	if err != nil || data.PositionTicks != 200 || data.PlayCount != 1 || data.LastPlayedAt != "heartbeat" {
		t.Fatalf("Data overlay=%+v err=%v", data, err)
	}
	dataMap, err := s.DataFor([]int64{id})
	if err != nil || dataMap[id].PositionTicks != 200 || dataMap[id].LastPlayedAt != "heartbeat" {
		t.Fatalf("DataFor overlay=%+v err=%v", dataMap[id], err)
	}
	if err := s.SavePlayback(id, 300, 2, "stopped", 300); err != nil {
		t.Fatal(err)
	}
	assertStored(300)
	if err := s.SavePlayback(id, 400, 2, "pending", -1); err != nil {
		t.Fatal(err)
	}
	assertStored(300)
	if err := s.FlushPlayback(); err != nil {
		t.Fatal(err)
	}
	assertStored(400)
	if data, err := s.Data(id); err != nil || data.PositionTicks != 400 {
		t.Fatalf("flushed Data=%+v err=%v", data, err)
	}
}
