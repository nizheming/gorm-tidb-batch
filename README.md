# gorm-tidb-batch

[![Test](https://github.com/nizheming/gorm-tidb-batch/actions/workflows/test.yml/badge.svg)](https://github.com/nizheming/gorm-tidb-batch/actions/workflows/test.yml)

开启 GORM 的 `PrepareStmt` 后，TiDB 预编译 `BATCH DELETE` 时会返回 **1295**。这个插件让单条 `BATCH` 语句走文本协议，普通 SQL 继续预编译并复用。

## 快速演示

在 Linux amd64 上安装 Go 1.25+ 后运行以下命令。脚本会下载并启动临时 TiDB 8.5.4，退出时自动清理。

```bash
git clone https://github.com/nizheming/gorm-tidb-batch.git
cd gorm-tidb-batch
./scripts/demo.sh
```

同一条删除语句在注册插件前返回 1295，注册后成功删除 5 行中的 4 行。普通查询换参数执行两次，只 Prepare 一次。

## 接入已有项目

```bash
go get github.com/nizheming/gorm-tidb-batch@latest
```

保留 GORM 的 `PrepareStmt: true`，在 MySQL DSN 中加入 `interpolateParams=true`，避免带 `?` 的 BATCH 触发驱动隐式预编译。初始化时注册一次插件，原有 `db.Exec` 调用无需修改。

```go
// import tidbbatch "github.com/nizheming/gorm-tidb-batch"

if err := db.Use(tidbbatch.Plugin{}); err != nil {
    return err
}
```

请在 `autocommit` 模式下、显式事务外执行 BATCH。出错时部分批次可能已提交，插件不会自动重试。

[完整示例与使用限制](docs/usage.md) · [识别逻辑、选型与性能测试](docs/design.md)
