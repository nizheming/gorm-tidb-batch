# gorm-tidb-batch

[![Test](https://github.com/nizheming/gorm-tidb-batch/actions/workflows/test.yml/badge.svg)](https://github.com/nizheming/gorm-tidb-batch/actions/workflows/test.yml)

在 GORM 全局开启 `PrepareStmt: true` 时，让 TiDB 的 `BATCH` 语句走文本协议，普通 SQL 继续预编译并复用。这个示例插件在执行前识别语句，不捕获 1295 后重试。

| 在同一张表上执行 | GORM 的行为 | TiDB 8.5.4 上的结果 |
| --- | --- | --- |
| 注册插件前执行带参数的 `BATCH DELETE` | 尝试 Prepare | 返回 1295，保留 5 行 |
| 注册后执行 `DRY RUN QUERY` | 跳过 Prepare | 返回划分批次的查询，保留 5 行 |
| 注册后执行原来的 `BATCH DELETE` | 跳过 Prepare | 删除 4 行，只剩下截止时间当天的记录 |
| 普通 `SELECT` 换参数执行两次 | 只调用一次 `PrepareContext` | 两次查询结果均符合预期 |

## 运行演示

在 Linux amd64 上，准备好 Go 1.25+、Bash、curl、tar 和 sha256sum，执行以下命令。

```bash
git clone https://github.com/nizheming/gorm-tidb-batch.git
cd gorm-tidb-batch
./scripts/demo.sh
```

脚本下载约 93 MiB 的 TiDB 8.5.4，校验 SHA-256，在本机回环地址的 14029 和 14030 端口启动临时实例。脚本退出时停止实例并清理临时目录。无需 Docker 或已有数据库。

已有 TiDB 测试实例时，也可以直接运行 [Go 示例](cmd/demo/main.go)。下面的命令假设本地 4000 端口有可用的 `test` 库。

```bash
TIDB_DSN='root@tcp(127.0.0.1:4000)/test' go run ./cmd/demo
```

示例需要建表、读写和删表权限。它只操作本次创建的随机命名表，自动开启驱动参数插值，并在返回时删除该表。请使用独立测试库。若目标版本已支持 BATCH 预编译，第一步的 1295 断言会失败。

典型输出如下，预览 SQL 中的随机表名已简写。

```text
Release Version: v8.5.4 | PrepareStmt=true | interpolateParams=true
1. Without plugin   | expected error 1295 | 5 rows unchanged
2. DRY RUN QUERY    | SELECT ... WHERE ... ORDER BY ...
3. With plugin      | 0 prepares | 5 → 1 rows
4. Ordinary SELECT  | 2 calls, 1 prepare | only id=5 remains
Cleanup OK
```

演示统计 GORM 对 `database/sql.PrepareContext` 的调用次数。它没有统计 TiDB 执行计划缓存命中率。

## 接入已有项目

```bash
go get github.com/nizheming/gorm-tidb-batch@latest
```

在初始化阶段注册一次插件。下面的 DSN 使用本地测试库，实际项目应沿用自己的连接配置并开启 `interpolateParams=true`。

```go
import (
    tidbbatch "github.com/nizheming/gorm-tidb-batch"
    "gorm.io/driver/mysql"
    "gorm.io/gorm"
)

func openDB() (*gorm.DB, error) {
    dsn := "root@tcp(127.0.0.1:4000)/test?charset=utf8mb4&interpolateParams=true"
    db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{PrepareStmt: true})
    if err != nil {
        return nil, err
    }
    if err := db.Use(tidbbatch.Plugin{}); err != nil {
        return nil, err
    }
    return db, nil
}
```

原有 `db.Exec` 调用方式不变。假设 `events.create_time` 是索引首列，先用 TiDB 的 `DRY RUN QUERY` 预览范围。

```go
cutoff := "2025-01-05 00:00:00"
var preview string
err := db.WithContext(ctx).Raw(
    "BATCH ON create_time LIMIT 20000 DRY RUN QUERY DELETE FROM events WHERE create_time < ?",
    cutoff,
).Scan(&preview).Error
```

确认范围后，在事务外执行删除。下面两种写法**只选一种**。

```go
// 只关心是否返回错误
err := db.WithContext(ctx).Exec(
    "BATCH ON create_time LIMIT 20000 DELETE FROM events WHERE create_time < ?", cutoff,
).Error
```

```go
// 需要读取 TiDB 返回的任务数和状态
var jobs struct {
    Count  int    `gorm:"column:number of jobs"`
    Status string `gorm:"column:job status"`
}
err := db.WithContext(ctx).Raw(
    "BATCH ON create_time LIMIT 20000 DELETE FROM events WHERE create_time < ?", cutoff,
).Scan(&jobs).Error
```

任务数和 GORM 的 `RowsAffected` 都不能代表实际删除行数。示例会另查表里的记录来验证结果。

## 为什么需要插件和驱动配置

```text
db.Exec(...) / db.Raw(...).Scan(...)
    ├─ 前缀筛选通过且 TiDB Parser 确认为单条 BATCH
    │    └─ 当前连接池 → 驱动绑定参数并发送文本 SQL → TiDB
    └─ 其他 SQL
         └─ GORM PreparedStmtDB → Prepare 一次 → 后续复用
```

1. **GORM 层**。全局启用 Prepare 后，即便 SQL 没有参数，GORM 仍可能显式调用 Prepare。[插件](plugin.go) 包装 `gorm:raw` 和 `gorm:row` 回调，仅在本次 BATCH 调用期间移除 `*gorm.PreparedStmtDB` 包装，退出时恢复原连接池。
2. **驱动层**。跳过 GORM 的 Prepare 后，如果 SQL 带参数，Go MySQL 驱动默认仍可能触发隐式 Prepare。开启 [interpolateParams](https://github.com/go-sql-driver/mysql#interpolateparams) 让驱动处理占位符。此配置影响同一 DSN 下的直接执行调用。建议使用 utf8mb4 和固定 SQL 模板，不要手工拼接参数。驱动无法完成插值时仍有可能返回 1295。

## 为什么用前缀筛选和 TiDB Parser

**只有 TiDB Parser 将整段 SQL 解析成一条 `*ast.NonTransactionalDMLStmt`，插件才会跳过 Prepare。** 前缀筛选让普通 SQL 省去解析开销。仅看开头的几个词容易认错语句，继续补正则还需要自行处理注释、引号、占位符和多语句边界。

| SQL 示例 | 旧版只看前缀 | 当前插件 |
| --- | --- | --- |
| ``BATCH ON`id` LIMIT 2 DELETE FROM events WHERE id < ?`` | 漏判，未识别紧跟 ON 的反引号 | 跳过 Prepare，反引号已分隔列名 |
| `BATCH LIMIT 2 SELECT 1` | 误判为 BATCH DML | 保留原路径，SELECT 不属于可分批的 DML |
| `BATCH LIMIT 2 DELETE FROM events; SELECT 1` | 误判为单条 BATCH | 保留原路径，包含两条语句 |
| `BATCH LIMIT 2 DELETE FROM events WHERE note = ';'` | 跳过 Prepare | 跳过 Prepare，字符串内的分号不分隔语句 |
| ``SELECT `batch`(id) FROM events``、``CALL `batch`(?)`` | 保留原路径 | 保留原路径，同名函数或过程不受影响 |

[识别逻辑](matcher.go) 先略过前导空白和普通注释，检查开头是否可能是 `BATCH`。候选语句交给 [TiDB v8.5.4 的 ParseOneStmt](https://github.com/pingcap/tidb/blob/v8.5.4/pkg/parser/yy_parser.go#L188-L200) 解析。解析器接收包含注释和 `?` 占位符的原始模板，插件不改写 SQL，也不拼接参数。执行前就能决定走哪条路径，避免根据错误码重放写操作。

遇到前导可执行注释、解析失败、多条语句或其他 AST 类型，插件沿用 GORM 原来的执行方式，数据库错误会正常返回。解析器使用默认 SQL 模式。如果应用会话的 SQL 模式或 TiDB 版本与之不同，合法语句也可能保留 Prepare 并返回 1295。AST 只确认[语句类型](https://github.com/pingcap/tidb/blob/v8.5.4/pkg/parser/parser.y#L15222-L15237)，索引和会话条件仍由 TiDB 检查。

### 选型成本

对同一个普通 SELECT 和同一个带参数的 BATCH DELETE 做[微基准测试](matcher_test.go)。下表是 Linux amd64、Go 1.25.0、单个逻辑处理器下 5 次测量的中位数，仅计 SQL 识别或解析，不含数据库执行时间。

| 输入 | 识别方式 | 每次耗时 | 每次分配字节数 |
| --- | --- | ---: | ---: |
| 普通 SELECT | 旧版前缀判断 | 10.0 ns | 0 B |
| 普通 SELECT | 当前插件，快速排除 | 10.5 ns | 0 B |
| 普通 SELECT | 每条都做完整解析，复用解析器 | 2.51 µs | 2,512 B |
| BATCH DELETE | 旧版前缀判断 | 31.3 ns | 0 B |
| BATCH DELETE | 当前插件，筛选后从池中取解析器 | 2.31 µs | 1,936 B |
| BATCH DELETE | 每次新建解析器并解析 | 5.90 µs | 18,992 B |

因此普通 SQL 只做快速筛选。BATCH 多花约 2.3 µs 换取完整的语法检查。`sync.Pool` 让每个并发调用独占一个解析器，减少重复初始化和内存分配。插件没有按 SQL 文本缓存判定结果。

引入独立的 `github.com/pingcap/tidb/pkg/parser` 模块后，示例程序从 11.9 MiB 增至 26.1 MiB。该模块自带的 `test_driver` 负责注册 AST 字面量和占位符构造器，实际连接仍使用 Go MySQL 驱动。

```bash
go test -run '^$' -bench 'Benchmark(IsBatch|ParserCost)$' -cpu 1 -benchtime=300ms -count=5
go build -trimpath -o /tmp/gorm-tidb-batch-demo ./cmd/demo
wc -c /tmp/gorm-tidb-batch-demo
```

旧版基线使用提交 [25ecc8b](https://github.com/nizheming/gorm-tidb-batch/commit/25ecc8bf2e49d4fb6c981b8528578b1a91c70361) 和相同的 `BenchmarkIsBatch` 用例。

## 适用范围

- 面向 GORM 的 MySQL 方言。演示验证了 GORM v1.31.2、gorm.io/driver/mysql v1.6.0、go-sql-driver/mysql v1.11.0 和 TiDB v8.5.4。
- 支持 `Exec`、`Raw(...).Scan()` 和 `Raw(...).Rows()`，可执行 `BATCH ON` 和 `BATCH LIMIT`。只传单条语句，保持 `multiStatements=false`。其他语句的 1295 原样返回。
- 检测到 GORM 或 `database/sql` 显式事务时返回 `tidbbatch.ErrInTransaction`。插件不会另取连接逃离事务。请确保会话开启 autocommit。TiDB 的非事务 DML 可能部分成功，出错后先核对数据范围。
- 使用读写分离时，确保 BATCH 发往可写节点，尤其是 `Raw(...).Scan()`。若其他插件也替换相同回调或包装连接池，请在应用的实际组合下验证路由。
- GORM 的 `Session{DryRun: true}` 只构造 SQL。TiDB 的 `DRY RUN QUERY` 会请求数据库生成查询。详见 [TiDB 非事务 DML](https://docs.pingcap.com/zh/tidb/stable/non-transactional-dml/) 和 [GORM 插件接口](https://gorm.io/docs/write_plugins.html)。

## 验证

```bash
go vet ./...
go test -race ./...
./scripts/demo.sh
```

[单元测试](plugin_test.go) 覆盖普通 SQL 的预编译复用、事务拒绝、错误透传、参数绑定、上下文取消和并发调用。最后一条命令会在真实 TiDB 进程上执行端到端验证。
