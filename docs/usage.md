# 演示与使用示例

[返回 README](../README.md) · [选型说明](design.md)

## 运行演示

在 Linux amd64 上准备好 Go 1.25+、Bash、curl、tar 和 sha256sum，然后在仓库根目录运行演示。

```bash
./scripts/demo.sh
```

脚本下载约 93 MiB 的 TiDB 8.5.4，校验 SHA-256，在本机回环地址的 14029 和 14030 端口启动临时实例。脚本退出时停止实例并清理临时目录。无需 Docker 或已有数据库。

已有 TiDB 测试实例时，也可以直接运行 [Go 示例](../cmd/demo/main.go)。下面的命令假设本地 4000 端口有可用的 `test` 库。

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

| 在同一张表上执行 | GORM 的行为 | TiDB 8.5.4 上的结果 |
| --- | --- | --- |
| 注册插件前执行带参数的 `BATCH DELETE` | 尝试 Prepare | 返回 1295，保留 5 行 |
| 注册后执行 `DRY RUN QUERY` | 跳过 Prepare | 返回划分批次的查询，保留 5 行 |
| 注册后执行原来的 `BATCH DELETE` | 跳过 Prepare | 删除 4 行，只剩下截止时间当天的记录 |
| 普通 `SELECT` 换参数执行两次 | 只调用一次 `PrepareContext` | 两次查询结果均符合预期 |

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

## 预览和执行 BATCH DELETE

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

[单元测试](../plugin_test.go) 覆盖普通 SQL 的预编译复用、事务拒绝、错误透传、参数绑定、上下文取消和并发调用。最后一条命令会在真实 TiDB 进程上执行端到端验证。
