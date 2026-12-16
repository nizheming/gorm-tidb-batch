// Package tidbbatch lets TiDB BATCH statements bypass GORM's prepared
// statement cache while keeping ordinary SQL on its original execution path.
package tidbbatch

import (
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"
)

// ErrInTransaction means the caller must run BATCH separately in autocommit mode.
var ErrInTransaction = errors.New("tidbbatch: BATCH requires autocommit outside a transaction")

// Plugin routes BATCH ON and BATCH LIMIT through the current underlying pool.
// Install once with db.Use(tidbbatch.Plugin{}) before serving requests.
// For bound parameters, enable interpolateParams=true in go-sql-driver/mysql.
type Plugin struct{}

func (Plugin) Name() string { return "tidbbatch" }

func (Plugin) Initialize(db *gorm.DB) error {
	if db.Dialector.Name() != "mysql" {
		return fmt.Errorf("tidbbatch: expected the mysql dialector, got %q", db.Dialector.Name())
	}

	// Exec uses raw. Raw(...).Rows() and Raw(...).Scan() use row, which
	// lets callers read TiDB's job status and DRY RUN output.
	raw, row := db.Callback().Raw(), db.Callback().Row()
	exec, query := raw.Get("gorm:raw"), row.Get("gorm:row")
	if exec == nil || query == nil {
		return errors.New("tidbbatch: missing gorm:raw or gorm:row callback")
	}
	if err := raw.Replace("gorm:raw", route(exec)); err != nil {
		return err
	}
	return row.Replace("gorm:row", route(query))
}

func route(next func(*gorm.DB)) func(*gorm.DB) {
	return func(db *gorm.DB) {
		stmt := db.Statement
		if db.DryRun || db.Error != nil || !isBatch(stmt.SQL.String()) {
			next(db)
			return
		}

		// Session(PrepareStmt: true) can nest wrappers. Never call db.DB():
		// it may return the root pool even when the caller is in a transaction.
		pool := stmt.ConnPool
		for {
			prepared, ok := pool.(*gorm.PreparedStmtDB)
			if !ok {
				break
			}
			pool = prepared.ConnPool
		}
		if _, inTx := pool.(gorm.TxCommitter); inTx {
			db.AddError(ErrInTransaction)
			return
		}

		original := stmt.ConnPool
		stmt.ConnPool = pool
		defer func() { stmt.ConnPool = original }()
		next(db)
	}
}

// Match just the two TiDB BATCH prefixes, never keywords in a string or
// another statement. Leave syntax validation and parameter binding to TiDB
// and the driver. Do not interpret executable comments as whitespace.
func isBatch(sql string) bool {
	sql = skipTrivia(sql)
	if !keyword(sql, "BATCH") {
		return false
	}
	sql = skipTrivia(sql[len("BATCH"):])
	return keyword(sql, "ON") || keyword(sql, "LIMIT")
}

const whitespace = " \t\r\n\v\f"

func keyword(sql, word string) bool {
	n := len(word)
	return len(sql) > n && strings.EqualFold(sql[:n], word) &&
		(strings.ContainsRune(whitespace, rune(sql[n])) || sql[n] == '#' ||
			strings.HasPrefix(sql[n:], "/*") || strings.HasPrefix(sql[n:], "--"))
}

func skipTrivia(sql string) string {
	for {
		sql = strings.TrimLeft(sql, whitespace)
		switch {
		case strings.HasPrefix(sql, "/*") && !strings.HasPrefix(sql, "/*!") && !strings.HasPrefix(sql, "/*T!"):
			_, rest, ok := strings.Cut(sql[2:], "*/")
			if !ok {
				return ""
			}
			sql = rest
		case strings.HasPrefix(sql, "#") || (strings.HasPrefix(sql, "--") &&
			len(sql) > 2 && strings.ContainsRune(whitespace, rune(sql[2]))):
			_, sql, _ = strings.Cut(sql, "\n")
		default:
			return sql
		}
	}
}
