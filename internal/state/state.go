package state

// CheckpointRow 是断点表中一行的快照，用于 CLI 展示。
type CheckpointRow struct {
	TableName  string
	Anchor     string
	AnchorKind string
	UpdatedAt  string
}

// ShardRow 是分片同步中一段的进度。
//
// Lo/Hi 是锚点列的区间边界（Lo 含、Hi 不含），以字符串存储以便同时适配四种方言；
// Hi 为空表示「尾段开放」（无上界），用于覆盖同步期间源端新增、超出初始 MAX 的行。
// Anchor 是该段已同步到的锚点值；Done 为真表示该段已跑完。
type ShardRow struct {
	TableName string
	ShardID   int
	Lo        string
	Hi        string
	Anchor    string
	Done      bool
	UpdatedAt string
}

// Backend 是「同步进度」状态的存储后端抽象。
// 两个实现：MySQL（进度存于目标库）与 SQLite（进度存于本地文件）。
// 通过 -state 选项切换，使水位表/断点表的物理位置可配置：
//   - 存于 MySQL 目标库：不污染外部、无需额外组件，但与数据同库；
//   - 存于本地 SQLite：不写入目标库、无需 DDL 权限，但失去与数据的事务原子性
//     （由「先提交数据、再写本地进度」+ 幂等写入兜底保证正确）。
type Backend interface {
	// EnsureWatermarkTable 创建（若不存在）增量水位表。
	EnsureWatermarkTable() error
	// EnsureCheckpointTable 创建（若不存在）全量断点表。
	EnsureCheckpointTable() error
	// EnsureWrittenRowsTable 创建（若不存在）已写入行数表。
	EnsureWrittenRowsTable() error
	// EnsureShardTable 创建（若不存在）分片进度表。
	EnsureShardTable() error

	// GetWatermark 读取表的水位值；found=false 表示尚未同步过。
	GetWatermark(table string) (value string, found bool, err error)
	// SetWatermark 写入/更新表的水位值。
	SetWatermark(table, value string) error

	// GetCheckpoint 读取表的全量断点（已同步到的最大锚点值）。
	GetCheckpoint(table string) (anchor, kind, updatedAt string, found bool, err error)
	// SetCheckpoint 写入/更新表的全量断点。
	SetCheckpoint(table, anchor, kind string) error
	// ClearCheckpoint 删除表的断点记录。
	ClearCheckpoint(table string) error
	// ListShards 按段号升序列出某表的分片进度；无记录返回空切片。
	ListShards(table string) ([]ShardRow, error)
	// SaveShard 写入/更新一段的进度（按 table+shard_id upsert）。
	SaveShard(row ShardRow) error
	// ClearShards 删除某表的全部分片记录。
	ClearShards(table string) error
	// ListCheckpoints 列出全部表的断点记录（按表名排序）。
	ListCheckpoints() ([]CheckpointRow, error)
	// ClearAllCheckpoints 删除全部表的断点记录。
	ClearAllCheckpoints() error

	// GetWrittenRows 读取表的全量同步已写入行数（由 syncer 周期性刷新）；
	// found=false 表示尚未写入或已被清除（同步未开始/已结束）。
	GetWrittenRows(table string) (count int64, found bool, err error)
	// GetSourceTotal 读取表的源端总行数（由 syncer 在同步开始时记录一次，供 monitor 计算进度分母）；
	// found=false 表示尚未记录。
	GetSourceTotal(table string) (total int64, found bool, err error)
	// SetWrittenRows 写入/更新表的源端总行数与已写入行数（sourceTotal 同步开始记一次，written 周期刷新）。
	SetWrittenRows(table string, sourceTotal, written int64) error
	// ClearWrittenRows 清除表的已写入行数记录（全量结束时调用）。
	ClearWrittenRows(table string) error

	// Close 释放后端持有资源（MySQL 后端由调用方管理连接，此处为空操作）。
	Close() error
}

// ParseSpec 解析 -state 选项：
//
//	"" 或 "mysql"        -> MySQL 后端（进度存于目标库）
//	"file"               -> 本地 SQLite，默认 ./godbsync_state.db
//	"file=/path/to.db"   -> 本地 SQLite，指定路径
//
// 无法识别时退回 mysql。
func ParseSpec(s string) (kind, path string) {
	switch {
	case s == "" || s == "mysql":
		return "mysql", ""
	case s == "file":
		return "sqlite", "godbsync_state.db"
	case len(s) > 5 && s[:5] == "file=":
		p := s[5:]
		if p == "" {
			p = "godbsync_state.db"
		}
		return "sqlite", p
	default:
		return "mysql", ""
	}
}
