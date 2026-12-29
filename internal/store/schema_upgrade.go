package store

import (
	"database/sql"
	"fmt"
)

// columnDef 描述一列在 SQLite ALTER TABLE ... ADD COLUMN 语句中的名称与完整定义（类型、约束、默认值）。
type columnDef struct {
	name       string
	definition string
}

// ensureColumns 按表实际存在的列补齐缺失列，避免每次启动都执行一批必然失败的 ALTER TABLE
// （既减少启动写锁/解析开销，也不再刷出 "duplicate column name" 错误）。
// db 为数据库连接池，table 为表名，cols 为期望存在的列定义列表。
// 无返回值错误时所有缺失列已补齐；查询 PRAGMA 或 ALTER TABLE 失败时返回错误（表已由上层建好）。
func ensureColumns(db *sql.DB, table string, cols []columnDef) error {
	// 表名与列定义均来自代码内的固定常量，不接受外部输入。
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return err
	}
	existing := make(map[string]bool, len(cols))
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, dataType string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &dataType, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			return err
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, col := range cols {
		if existing[col.name] {
			continue
		}
		if _, err := db.Exec("ALTER TABLE " + table + " ADD COLUMN " + col.name + " " + col.definition); err != nil {
			return fmt.Errorf("add column %s.%s: %w", table, col.name, err)
		}
	}
	return nil
}
