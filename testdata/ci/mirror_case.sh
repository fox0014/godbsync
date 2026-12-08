#!/usr/bin/env bash
# mirror 对账回归用例（跨方言）。
#
# 覆盖三件「增量模式永远做不到」的事，这也是本功能存在的理由：
#   1. 源端删除能否被发现（增量只追水位之后的插入，删行永远带不过去）
#   2. 改非水位列能否被发现（增量按水位列筛选，改了别的列根本不进查询）
#   3. apply 之后是否真的收敛（再跑一次必须是 0/0/0，否则"修复"只是把差异换个形状）
#
# 另有一层目的：让 dialect.RowDeleter 的方言实现真正被执行一次。
# DELETE 永远发生在【目标端】，所以要覆盖哪份实现，就把该方言放在 target：
#   mysql2mysql     → mysql.RowDeleter
#   mysql2pg        → postgresql.RowDeleter（$n 占位符）
#   mysql2sqlserver → sqlserver.RowDeleter（@pn + 2100 参数上限）
#   mysql2oracle    → oracle.RowDeleter（:n + IN 列表 1000 项上限）
#
# 断言精确到每类差异的行数，而不是"跑完没报错"——数字对不上就说明比对逻辑偏了。
#
# 用法（在 CI step 内，连接参数由 $GITHUB_ENV 提供）：
#   SRC_DIALECT=mysql DST_DIALECT=postgresql \
#   SRC_CID=... DST_CID=... SRC_USER=... DST_USER=... \
#   SRC_DB=... DST_DB=... DB_PASS=... ./testdata/ci/mirror_case.sh
set -euo pipefail

SRC_DIALECT=${SRC_DIALECT:?需要源方言}
DST_DIALECT=${DST_DIALECT:?需要目标方言}
SRC_CID=${SRC_CID:?需要源容器 id}
DST_CID=${DST_CID:?需要目标容器 id}
DB_PASS=${DB_PASS:?需要数据库密码}
SRC_USER=${SRC_USER:-root}
DST_USER=${DST_USER:-root}
# 用 ${VAR-def} 而非 ${VAR:-def}：CI 里 Oracle 的 database 由 resolve 输出为空串，
# 冒号形式会把空串替换成默认值，生成的 config 就与 ci-full.yaml 不一致了。
SRC_DB=${SRC_DB-srcdb}
DST_DB=${DST_DB-dstdb}
SRC_SERVICE=${SRC_SERVICE:-}
DST_SERVICE=${DST_SERVICE:-}
SRC_SCHEMA=${SRC_SCHEMA:-}
DST_SCHEMA=${DST_SCHEMA:-}
SRC_PORT=${SRC_PORT:-21000}
DST_PORT=${DST_PORT:-22000}
TABLE=T_MIRROR

echo "=== 方向 ${SRC_DIALECT} → ${DST_DIALECT} ==="

exec_sql() { # dialect cid user db service sql
  DB_DIALECT=$1 DB_CID=$2 DB_USER=$3 DB_PASS="$DB_PASS" \
    DB_NAME=$4 DB_SERVICE=$5 testdata/ci/dbctl.sh exec "$6"
}
src_sql() { exec_sql "$SRC_DIALECT" "$SRC_CID" "$SRC_USER" "$SRC_DB" "$SRC_SERVICE" "$1"; }
dst_sql() { exec_sql "$DST_DIALECT" "$DST_CID" "$DST_USER" "$DST_DB" "$DST_SERVICE" "$1"; }

# ---------------------------------------------------------------------------
# 建表：标识符一律裸大写，与 testdata/seed/*.sql 保持同一风格。
# 例外是 PostgreSQL —— 未加引号的大写会被折叠成小写，而 godbsync 的
# QuoteIdentifier 会用双引号原样引用（"ID"），裸写会导致列不存在。
# ---------------------------------------------------------------------------
ddl_for() {
  case "$1" in
    mysql)      echo "CREATE TABLE ${TABLE} (ID INT NOT NULL PRIMARY KEY, V VARCHAR(32), AMOUNT DECIMAL(18,4)) ENGINE=InnoDB" ;;
    postgresql) echo "CREATE TABLE \"${TABLE}\" (\"ID\" INTEGER NOT NULL PRIMARY KEY, \"V\" VARCHAR(32), \"AMOUNT\" NUMERIC(18,4))" ;;
    sqlserver)  echo "CREATE TABLE ${TABLE} (ID INT NOT NULL PRIMARY KEY, V VARCHAR(32), AMOUNT DECIMAL(18,4))" ;;
    oracle)     echo "CREATE TABLE ${TABLE} (ID NUMBER(10) NOT NULL PRIMARY KEY, V VARCHAR2(32), AMOUNT NUMBER(18,4))" ;;
    *) echo "未知方言: $1" >&2; return 1 ;;
  esac
}

# 种子：100 行同构数据，AMOUNT 带小数位，用于顺带确认 DECIMAL 不会被误判成差异。
seed_for() {
  case "$1" in
    mysql)
      echo "INSERT INTO ${TABLE} (ID, V, AMOUNT)
            WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n < 100)
            SELECT n, CONCAT('v', LPAD(n, 3, '0')), n * 1.5 FROM seq" ;;
    postgresql)
      echo "INSERT INTO \"${TABLE}\" (\"ID\", \"V\", \"AMOUNT\")
            SELECT g, 'v' || lpad(g::text, 3, '0'), g * 1.5 FROM generate_series(1, 100) AS g" ;;
    sqlserver)
      echo "WITH seq AS (SELECT 1 AS n UNION ALL SELECT n+1 FROM seq WHERE n < 100)
            INSERT INTO ${TABLE} (ID, V, AMOUNT)
            SELECT n, 'v' + RIGHT('000' + CAST(n AS VARCHAR(3)), 3), n * 1.5 FROM seq" ;;
    oracle)
      echo "INSERT INTO ${TABLE} (ID, V, AMOUNT)
            SELECT LEVEL, 'v' || LPAD(LEVEL, 3, '0'), LEVEL * 1.5 FROM dual CONNECT BY LEVEL <= 100" ;;
    *) echo "未知方言: $1" >&2; return 1 ;;
  esac
}

# 源端插 3 行：Oracle 不支持多行 VALUES，单独走 INSERT ALL。
# 注意：本用例当前所有方向都以 MySQL 作源（取差异的 UPDATE/DELETE 也只在源端执行），
# 所以这里和后两步的标识符都是裸大写。若将来把 PG 放到源端，需按 ddl_for 的做法
# 给标识符补双引号，否则会被折叠成小写而报列不存在。
insert3_for() {
  case "$1" in
    postgresql)
      echo "INSERT INTO \"${TABLE}\" (\"ID\", \"V\", \"AMOUNT\") VALUES (101,'new101',1.0000),(102,'new102',2.0000),(103,'new103',3.0000)" ;;
    oracle)
      echo "INSERT ALL
              INTO ${TABLE} VALUES (101, 'new101', 1.0000)
              INTO ${TABLE} VALUES (102, 'new102', 2.0000)
              INTO ${TABLE} VALUES (103, 'new103', 3.0000)
            SELECT 1 FROM dual" ;;
    *)
      echo "INSERT INTO ${TABLE} (ID, V, AMOUNT) VALUES (101,'new101',1.0000),(102,'new102',2.0000),(103,'new103',3.0000)" ;;
  esac
}

echo "=== 1. 两侧建同名表并灌入 100 行相同数据 ==="
src_sql "$(ddl_for "$SRC_DIALECT")"
dst_sql "$(ddl_for "$DST_DIALECT")"
src_sql "$(seed_for "$SRC_DIALECT")"
dst_sql "$(seed_for "$DST_DIALECT")"

echo "=== 2. 制造三类差异：源端增 3、改 2、删 1 ==="
src_sql "$(insert3_for "$SRC_DIALECT")"
# 20/21 两行只改 V 列，不动 ID，模拟"改了非水位列"——增量永远发现不了这类改动。
src_sql "UPDATE ${TABLE} SET V = 'changed' WHERE ID IN (20, 21)"
src_sql "DELETE FROM ${TABLE} WHERE ID = 10"

cat > ci-mirror.yaml <<EOF
source:
  dialect: ${SRC_DIALECT}
  host: 127.0.0.1
  port: ${SRC_PORT}
  username: "${SRC_USER}"
  password: "${DB_PASS}"
  service: "${SRC_SERVICE}"
  database: "${SRC_DB}"
  schema: "${SRC_SCHEMA}"
  charset: utf8mb4
  timezone: UTC
target:
  dialect: ${DST_DIALECT}
  host: 127.0.0.1
  port: ${DST_PORT}
  username: "${DST_USER}"
  password: "${DB_PASS}"
  service: "${DST_SERVICE}"
  database: "${DST_DB}"
  schema: "${DST_SCHEMA}"
  charset: utf8mb4
  timezone: UTC
state:
  backend: sqlite
  path: ci-mirror-state.db
tables:
  - name: ${TABLE}
    mode: mirror
    mirror:
      allow_delete: true
      # 故意配小，让 100 行也切成多块，顺带验证分块边界不会漏行或重复。
      chunk_rows: 30
EOF

echo "=== 3. 对账（只读）：应报 插入3 / 更新2 / 删除1，退出码 1 ==="
set +e
./godbsync mirror -config ci-mirror.yaml -report json > mirror-before.json
rc=$?
set -e
if [ "$rc" -ne 1 ]; then
  echo "FAIL: 存在差异时退出码应为 1，实际 $rc"
  cat mirror-before.json || true
  exit 1
fi

python3 - <<'PY'
import json, sys
rows = json.load(open("mirror-before.json"))
if not rows:
    sys.exit("FAIL: 报告为空")
d = rows[0]
exp = {"inserts": 3, "updates": 2, "deletes": 1}
got = {k: d.get(k) for k in exp}
if got != exp:
    sys.exit(f"FAIL: 差异统计不符，期望 {exp}，实际 {got}\n完整报告: {d}")
if d.get("precision_diffs"):
    sys.exit(f"FAIL: 不应有精度差异，实际 {d['precision_diffs']}")
print(f"OK: 差异统计正确 {got}")
PY

echo "=== 4. apply 修复，再对账应为 0/0/0 且退出码 0 ==="
# 这一步是 RowDeleter 真正被执行的地方：目标端的 DELETE 必须干净删掉 ID=10。
# 若复跑仍报 deletes=1，说明删除条件没命中——占位符（? / $n / @pn / :n）、
# 引号风格或标识符大小写，三者必有一个出了问题。
./godbsync mirror -config ci-mirror.yaml --apply

set +e
./godbsync mirror -config ci-mirror.yaml -report json > mirror-after.json
rc=$?
set -e
if [ "$rc" -ne 0 ]; then
  echo "FAIL: 修复后应无差异（退出码 0），实际 $rc"
  cat mirror-after.json || true
  exit 1
fi

python3 - <<'PY'
import json, sys
d = json.load(open("mirror-after.json"))[0]
for k in ("inserts", "updates", "deletes"):
    if d.get(k):
        sys.exit(f"FAIL: 修复后仍有 {k}={d[k]}，未收敛")
print("OK: 修复后两侧一致")
PY

echo "=== 5. 独立校验（validate）确认行数与内容一致 ==="
./godbsync validate -config ci-mirror.yaml

echo "mirror 对账回归全部通过（${SRC_DIALECT} → ${DST_DIALECT}）"
