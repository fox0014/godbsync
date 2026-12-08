package state

import (
	"database/sql"
	"fmt"

	_ "modernc.org/sqlite"
)

// sqliteBackend 把进度表存于本地 SQLite 文件（纯 Go，无 CGO）。
type sqliteBackend struct {
	db *sql.DB
}

// OpenSQLite 打开（或创建）本地 SQLite 状态库，并确保两张表存在。
// 由于是工具专属文件，建表在打开时完成，故 checkpoint 命令可不连任何数据库直接查看。
func OpenSQLite(path string) (Backend, error) {
	// 连接串附带 busy_timeout，避免并发写入立即返回 SQLITE_BUSY。
	// 单连接上限：SQLite 只支持单 writer，限制最大连接数为 1 可在 Go 层面
	// 串行化所有数据库操作，彻底消除 "database is locked"。
	dsn := path + "?_busy_timeout=5000&_journal_mode=WAL"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开本地状态库失败: %w", err)
	}
	db.SetMaxOpenConns(1)

	b := &sqliteBackend{db: db}
	if err := b.EnsureWatermarkTable(); err != nil {
		db.Close()
		return nil, err
	}
	if err := b.EnsureCheckpointTable(); err != nil {
		db.Close()
		return nil, err
	}
	if err := b.EnsureWrittenRowsTable(); err != nil {
		db.Close()
		return nil, err
	}
	if err := b.EnsureShardTable(); err != nil {
		db.Close()
		return nil, err
	}
	return b, nil
}

func (b *sqliteBackend) EnsureWatermarkTable() error {
	ddl := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
		table_name TEXT PRIMARY KEY,
		watermark  TEXT NOT NULL,
		updated_at  TEXT NOT NULL
	)`, watermarkTable)
	if _, err := b.db.Exec(ddl); err != nil {
		return fmt.Errorf("创建水位表失败: %w", err)
	}
	return nil
}

func (b *sqliteBackend) GetWatermark(table string) (value string, found bool, err error) {
	q := fmt.Sprintf("SELECT watermark FROM %s WHERE table_name = ?", watermarkTable)
	var v string
	if e := b.db.QueryRow(q, table).Scan(&v); e != nil {
		if e == sql.ErrNoRows {
			return "", false, nil
		}
		return "", false, fmt.Errorf("读取水位失败: %w", e)
	}
	return v, true, nil
}

func (b *sqliteBackend) SetWatermark(table, value string) error {
	q := fmt.Sprintf(`INSERT INTO %s (table_name, watermark, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(table_name) DO UPDATE SET watermark = excluded.watermark, updated_at = CURRENT_TIMESTAMP`, watermarkTable)
	if _, err := b.db.Exec(q, table, value); err != nil {
		return fmt.Errorf("写入水位失败: %w", err)
	}
	return nil
}

func (b *sqliteBackend) EnsureCheckpointTable() error {
	ddl := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
		table_name  TEXT PRIMARY KEY,
		anchor      TEXT NOT NULL,
		anchor_kind TEXT NOT NULL,
		updated_at  TEXT NOT NULL
	)`, checkpointTable)
	if _, err := b.db.Exec(ddl); err != nil {
		return fmt.Errorf("创建断点表失败: %w", err)
	}
	return nil
}

func (b *sqliteBackend) GetCheckpoint(table string) (anchor, kind, updatedAt string, found bool, err error) {
	q := fmt.Sprintf("SELECT anchor, anchor_kind, updated_at FROM %s WHERE table_name = ?", checkpointTable)
	var a, k, u string
	if e := b.db.QueryRow(q, table).Scan(&a, &k, &u); e != nil {
		if e == sql.ErrNoRows {
			return "", "", "", false, nil
		}
		return "", "", "", false, fmt.Errorf("读取断点失败: %w", e)
	}
	return a, k, u, true, nil
}

func (b *sqliteBackend) SetCheckpoint(table, anchor, kind string) error {
	q := fmt.Sprintf(`INSERT INTO %s (table_name, anchor, anchor_kind, updated_at) VALUES (?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(table_name) DO UPDATE SET anchor = excluded.anchor, anchor_kind = excluded.anchor_kind, updated_at = CURRENT_TIMESTAMP`, checkpointTable)
	if _, err := b.db.Exec(q, table, anchor, kind); err != nil {
		return fmt.Errorf("写入断点失败: %w", err)
	}
	return nil
}

func (b *sqliteBackend) ClearCheckpoint(table string) error {
	q := fmt.Sprintf("DELETE FROM %s WHERE table_name = ?", checkpointTable)
	if _, err := b.db.Exec(q, table); err != nil {
		return fmt.Errorf("清除断点失败: %w", err)
	}
	return nil
}

func (b *sqliteBackend) ListCheckpoints() ([]CheckpointRow, error) {
	q := fmt.Sprintf("SELECT table_name, anchor, anchor_kind, updated_at FROM %s ORDER BY table_name ASC", checkpointTable)
	rows, err := b.db.Query(q)
	if err != nil {
		return nil, fmt.Errorf("列举断点失败: %w", err)
	}
	defer rows.Close()
	var out []CheckpointRow
	for rows.Next() {
		var r CheckpointRow
		if e := rows.Scan(&r.TableName, &r.Anchor, &r.AnchorKind, &r.UpdatedAt); e != nil {
			return nil, fmt.Errorf("读取断点行失败: %w", e)
		}
		out = append(out, r)
	}
	if e := rows.Err(); e != nil {
		return nil, fmt.Errorf("遍历断点失败: %w", e)
	}
	return out, nil
}

func (b *sqliteBackend) ClearAllCheckpoints() error {
	q := fmt.Sprintf("DELETE FROM %s", checkpointTable)
	if _, err := b.db.Exec(q); err != nil {
		return fmt.Errorf("清除全部断点失败: %w", err)
	}
	return nil
}

// ---- 已写入行数（供 monitor 实时进度展示） ----

func (b *sqliteBackend) EnsureWrittenRowsTable() error {
	ddl := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
		table_name   TEXT PRIMARY KEY,
		source_total BIGINT NOT NULL DEFAULT 0,
		written_rows BIGINT NOT NULL DEFAULT 0,
		updated_at   TEXT NOT NULL
	)`, writtenRowsTable)
	if _, err := b.db.Exec(ddl); err != nil {
		return fmt.Errorf("创建已写入行数表失败: %w", err)
	}
	// 迁移：旧表可能只有 (table_name, written_rows, updated_at) 三列，补 source_total。
	if !sqliteHasColumn(b.db, writtenRowsTable, "source_total") {
		alt := fmt.Sprintf("ALTER TABLE %s ADD COLUMN source_total BIGINT NOT NULL DEFAULT 0", writtenRowsTable)
		if _, err := b.db.Exec(alt); err != nil {
			return fmt.Errorf("迁移 written_rows 表失败: %w", err)
		}
	}
	return nil
}

// sqliteHasColumn 判断表是否含指定列（用于旧表结构迁移）。
func sqliteHasColumn(db *sql.DB, table, col string) bool {
	rows, err := db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return false
		}
		if name == col {
			return true
		}
	}
	return false
}

func (b *sqliteBackend) GetWrittenRows(table string) (int64, bool, error) {
	q := fmt.Sprintf("SELECT written_rows FROM %s WHERE table_name = ?", writtenRowsTable)
	var n int64
	if e := b.db.QueryRow(q, table).Scan(&n); e != nil {
		if e == sql.ErrNoRows {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("读取已写入行数失败: %w", e)
	}
	return n, true, nil
}

func (b *sqliteBackend) GetSourceTotal(table string) (int64, bool, error) {
	q := fmt.Sprintf("SELECT source_total FROM %s WHERE table_name = ?", writtenRowsTable)
	var n int64
	if e := b.db.QueryRow(q, table).Scan(&n); e != nil {
		if e == sql.ErrNoRows {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("读取源总行数失败: %w", e)
	}
	return n, true, nil
}

func (b *sqliteBackend) SetWrittenRows(table string, sourceTotal, written int64) error {
	q := fmt.Sprintf(`INSERT INTO %s (table_name, source_total, written_rows, updated_at) VALUES (?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(table_name) DO UPDATE SET source_total = excluded.source_total, written_rows = excluded.written_rows, updated_at = CURRENT_TIMESTAMP`, writtenRowsTable)
	if _, err := b.db.Exec(q, table, sourceTotal, written); err != nil {
		return fmt.Errorf("写入已写入行数失败: %w", err)
	}
	return nil
}

func (b *sqliteBackend) ClearWrittenRows(table string) error {
	q := fmt.Sprintf("DELETE FROM %s WHERE table_name = ?", writtenRowsTable)
	if _, err := b.db.Exec(q, table); err != nil {
		return fmt.Errorf("清除已写入行数失败: %w", err)
	}
	return nil
}

func (b *sqliteBackend) EnsureShardTable() error {
	ddl := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
		table_name TEXT NOT NULL,
		shard_id   INTEGER NOT NULL,
		lo_value   TEXT NOT NULL DEFAULT '',
		hi_value   TEXT NOT NULL DEFAULT '',
		anchor     TEXT NOT NULL DEFAULT '',
		done       INTEGER NOT NULL DEFAULT 0,
		updated_at TEXT NOT NULL,
		PRIMARY KEY (table_name, shard_id)
	)`, shardTable)
	if _, err := b.db.Exec(ddl); err != nil {
		return fmt.Errorf("创建分片进度表失败: %w", err)
	}
	return nil
}

func (b *sqliteBackend) ListShards(table string) ([]ShardRow, error) {
	q := fmt.Sprintf("SELECT table_name, shard_id, lo_value, hi_value, anchor, done, updated_at FROM %s WHERE table_name = ? ORDER BY shard_id ASC", shardTable)
	rows, err := b.db.Query(q, table)
	if err != nil {
		return nil, fmt.Errorf("读取分片进度失败: %w", err)
	}
	defer rows.Close()
	var out []ShardRow
	for rows.Next() {
		var (
			r    ShardRow
			done int
		)
		if e := rows.Scan(&r.TableName, &r.ShardID, &r.Lo, &r.Hi, &r.Anchor, &done, &r.UpdatedAt); e != nil {
			return nil, fmt.Errorf("读取分片进度行失败: %w", e)
		}
		r.Done = done != 0
		out = append(out, r)
	}
	if e := rows.Err(); e != nil {
		return nil, fmt.Errorf("遍历分片进度失败: %w", e)
	}
	return out, nil
}

func (b *sqliteBackend) SaveShard(row ShardRow) error {
	q := fmt.Sprintf(`INSERT INTO %s (table_name, shard_id, lo_value, hi_value, anchor, done, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(table_name, shard_id) DO UPDATE SET
			lo_value = excluded.lo_value, hi_value = excluded.hi_value,
			anchor = excluded.anchor, done = excluded.done, updated_at = CURRENT_TIMESTAMP`, shardTable)
	done := 0
	if row.Done {
		done = 1
	}
	if _, err := b.db.Exec(q, row.TableName, row.ShardID, row.Lo, row.Hi, row.Anchor, done); err != nil {
		return fmt.Errorf("写入分片进度失败: %w", err)
	}
	return nil
}

func (b *sqliteBackend) ClearShards(table string) error {
	q := fmt.Sprintf("DELETE FROM %s WHERE table_name = ?", shardTable)
	if _, err := b.db.Exec(q, table); err != nil {
		return fmt.Errorf("清除分片进度失败: %w", err)
	}
	return nil
}

func (b *sqliteBackend) Close() error { return b.db.Close() }
