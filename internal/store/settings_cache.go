package store

import (
	"database/sql"
)

// Setting 读取一条设置；不存在时返回空串（不报错，便于「缺省走代码默认」）。
// key 为设置键；若全量缓存已加载则直接读内存，否则走主键点查。
func (s *Store) Setting(key string) (string, error) {
	s.settingsMu.Lock()
	if s.settingsLoaded {
		value := s.settingsCache[key]
		s.settingsMu.Unlock()
		return value, nil
	}
	s.settingsMu.Unlock()
	var value string
	err := s.db.QueryRow("SELECT value FROM settings WHERE key=?", key).Scan(&value)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return value, err
}

// SetSetting 写入一条设置并同步更新已加载的内存缓存。
// key 为设置键，value 为设置值；写入数据库失败时返回错误且不修改缓存。
// settingsMu 覆盖写库与缓存更新全过程，保证并发写入时缓存值不会回退到旧值。
func (s *Store) SetSetting(key, value string) error {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	_, err := s.db.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	if err != nil {
		return err
	}
	if s.settingsLoaded && s.settingsCache != nil {
		s.settingsCache[key] = value
	}
	return nil
}

// DeleteSetting 删除一条设置并同步从内存缓存中移除。
// key 为要删除的设置键；键不存在视为成功；数据库错误会作为返回值返回。
func (s *Store) DeleteSetting(key string) error {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	_, err := s.db.Exec(`DELETE FROM settings WHERE key=?`, key)
	if err != nil {
		return err
	}
	if s.settingsLoaded && s.settingsCache != nil {
		delete(s.settingsCache, key)
	}
	return nil
}

// Settings 返回全部设置项的副本（调用方可安全修改返回值，不影响缓存）。
// 首次调用从 SQLite 全量读取并缓存，后续由 SetSetting/DeleteSetting 增量维护缓存。
func (s *Store) Settings() (map[string]string, error) {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	if !s.settingsLoaded {
		rows, err := s.db.Query("SELECT key,value FROM settings")
		if err != nil {
			return nil, err
		}
		loaded := make(map[string]string)
		for rows.Next() {
			var key, value string
			if err := rows.Scan(&key, &value); err != nil {
				rows.Close()
				return nil, err
			}
			loaded[key] = value
		}
		readErr := rows.Err()
		rows.Close()
		if readErr != nil {
			return nil, readErr
		}
		s.settingsCache = loaded
		s.settingsLoaded = true
	}
	out := make(map[string]string, len(s.settingsCache))
	for key, value := range s.settingsCache {
		out[key] = value
	}
	return out, nil
}
