#!/usr/bin/env bash
# mirror 对账回归用例（mysql → mysql）。
#
# 覆盖三件「增量模式永远做不到」的事，这也是本功能存在的理由：
#   1. 源端删除能否被发现（增量只追水位之后的插入，删行永远带不过去）
#   2. 改非水位列能否被发现（增量按水位列筛选，改了别的列根本不进查询）
#   3. apply 之后是否真的收敛（再跑一次必须是 0/0/0，否则"修复"只是把差异换个形状）
#
# 断言精确到每类差异的行数，而不是"跑完没报错"——数字对不上就说明比对逻辑偏了。
#
# 用法（在 CI step 内）：
#   SRC_CID=<容器id> DST_CID=<容器id> DB_PASS=<密码> ./testdata/ci/mirror_case.sh
set -euo pipefail

SRC_CID=${SRC_CID:?需要源容器 id}
DST_CID=${DST_CID:?需要目标容器 id}
DB_PASS=${DB_PASS:?需要数据库密码}
SRC_DB=${SRC_DB:-srcdb}
DST_DB=${DST_DB:-dstdb}

run_sql() {
  DB_DIALECT=mysql DB_CID="$1" DB_USER=root DB_PASS="$DB_PASS" \
    DB_NAME="$2" DB_SERVICE="" testdata/ci/dbctl.sh exec "$3"
}

echo "=== 1. 两侧建同名表并灌入 100 行相同数据 ==="
DDL="CREATE TABLE T_MIRROR (ID INT NOT NULL PRIMARY KEY, V VARCHAR(32), AMOUNT DECIMAL(18,4)) ENGINE=InnoDB"
SEED="INSERT INTO T_MIRROR (ID, V, AMOUNT)
      WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n < 100)
      SELECT n, CONCAT('v', LPAD(n, 3, '0')), n * 1.5 FROM seq"
for pair in "$SRC_CID|$SRC_DB" "$DST_CID|$DST_DB"; do
  cid=${pair%%|*}
  db=${pair##*|}
  run_sql "$cid" "$db" "$DDL"
  run_sql "$cid" "$db" "$SEED"
done

echo "=== 2. 制造三类差异：源端增 3、改 2、删 1 ==="
run_sql "$SRC_CID" "$SRC_DB" \
  "INSERT INTO T_MIRROR (ID, V, AMOUNT) VALUES (101,'new101',1.0000),(102,'new102',2.0000),(103,'new103',3.0000)"
# 21 号行的流水号带小数尾零，顺带验证 DECIMAL(18,4) 与目标端的字面差异不会被误判成 UPDATE。
run_sql "$SRC_CID" "$SRC_DB" "UPDATE T_MIRROR SET V='changed' WHERE ID IN (20, 21)"
run_sql "$SRC_CID" "$SRC_DB" "DELETE FROM T_MIRROR WHERE ID = 10"

cat > ci-mirror.yaml <<EOF
source:
  dialect: mysql
  host: 127.0.0.1
  port: ${SRC_PORT:-21000}
  username: "root"
  password: "${DB_PASS}"
  database: "${SRC_DB}"
  charset: utf8mb4
  timezone: UTC
target:
  dialect: mysql
  host: 127.0.0.1
  port: ${DST_PORT:-22000}
  username: "root"
  password: "${DB_PASS}"
  database: "${DST_DB}"
  charset: utf8mb4
  timezone: UTC
state:
  backend: sqlite
  path: ci-mirror-state.db
tables:
  - name: T_MIRROR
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

echo "mirror 对账回归全部通过"
