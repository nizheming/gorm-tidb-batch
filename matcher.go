package tidbbatch

import (
	"strings"
	"sync"

	"github.com/pingcap/tidb/pkg/parser"
	"github.com/pingcap/tidb/pkg/parser/ast"
	// Register literal and placeholder constructors for the standalone parser.
	_ "github.com/pingcap/tidb/pkg/parser/test_driver"
)

// A parser has mutable state. Each call owns its parser until the AST check ends.
var parsers = sync.Pool{New: func() any { return parser.New() }}

func isBatch(sql string) bool {
	// This filter only rules out ordinary SQL. Parse the original template,
	// including comments and placeholders, before changing how it executes.
	const prefix = "BATCH"
	candidate := skipTrivia(sql)
	if len(candidate) < len(prefix) || !strings.EqualFold(candidate[:len(prefix)], prefix) {
		return false
	}

	p := parsers.Get().(*parser.Parser)
	stmt, err := p.ParseOneStmt(sql, "", "")
	_, batch := stmt.(*ast.NonTransactionalDMLStmt)
	parsers.Put(p)
	return err == nil && batch
}

const whitespace = " \t\r\n\v\f"

// Only skip ordinary leading comments. Executable comments may change the SQL.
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
