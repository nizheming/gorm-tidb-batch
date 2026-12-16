# BATCH 语句的识别与选型

[返回 README](../README.md)

TiDB 8.5.4 在预编译 `BATCH` 时返回 1295。插件要让这些语句通过文本协议执行，同时保留普通 SQL 的预编译和复用。为避免误重试写操作，插件在执行前判断语句类型，执行失败时直接返回错误。

## 为什么需要插件和驱动配置

```text
db.Exec(...) / db.Raw(...).Scan(...)
    ├─ 前缀筛选通过且 TiDB Parser 确认为单条 BATCH
    │    └─ 当前连接池 → 驱动绑定参数并发送文本 SQL → TiDB
    └─ 其他 SQL
         └─ GORM PreparedStmtDB → Prepare 一次 → 后续复用
```

1. **GORM 层**。全局启用 Prepare 后，即便 SQL 没有参数，GORM 仍可能显式调用 Prepare。[插件](../plugin.go) 包装 `gorm:raw` 和 `gorm:row` 回调，仅在本次 BATCH 调用期间移除 `*gorm.PreparedStmtDB` 包装，退出时恢复原连接池。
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

[识别逻辑](../matcher.go) 先略过前导空白和普通注释，检查开头是否可能是 `BATCH`。候选语句交给 [TiDB v8.5.4 的 ParseOneStmt](https://github.com/pingcap/tidb/blob/v8.5.4/pkg/parser/yy_parser.go#L188-L200) 解析。解析器接收包含注释和 `?` 占位符的原始模板，插件不改写 SQL，也不拼接参数。执行前就能决定走哪条路径，避免根据错误码重放写操作。

遇到前导可执行注释、解析失败、多条语句或其他 AST 类型，插件沿用 GORM 原来的执行方式，数据库错误会正常返回。解析器使用默认 SQL 模式。如果应用会话的 SQL 模式或 TiDB 版本与之不同，合法语句也可能保留 Prepare 并返回 1295。AST 只确认[语句类型](https://github.com/pingcap/tidb/blob/v8.5.4/pkg/parser/parser.y#L15222-L15237)，索引和会话条件仍由 TiDB 检查。

## 选型成本

对同一个普通 SELECT 和同一个带参数的 BATCH DELETE 做[微基准测试](../matcher_test.go)。下表是 Linux amd64、Go 1.25.0、单个逻辑处理器下 5 次测量的中位数，仅计 SQL 识别或解析，不含数据库执行时间。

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
