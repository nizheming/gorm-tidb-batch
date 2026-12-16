package tidbbatch

import (
	"testing"

	"github.com/pingcap/tidb/pkg/parser"
)

func TestIsBatch(t *testing.T) {
	for _, query := range []string{
		batch,
		"BATCH ON`created_at` LIMIT 2 DELETE FROM events WHERE created_at < ?",
		"BATCH LIMIT 2 DELETE FROM events WHERE note = ';SELECT 1';",
		"BATCH ON db1.events.id LIMIT 2 DRY RUN DELETE FROM events WHERE id < ?",
		"batch limit 5 UPDATE t SET x=1", " BaTcH\nON t.id LIMIT 10 DELETE FROM t",
		"/* trace */ -- caller\n# another\nBATCH/* split */LIMIT 2 INSERT INTO t SELECT * FROM s",
		"BATCH ON id LIMIT 1 DRY RUN QUERY REPLACE INTO t SELECT * FROM s",
	} {
		if !isBatch(query) {
			t.Errorf("missed %q", query)
		}
	}
	for _, query := range []string{
		"SELECT `batch`(id) FROM events", "CALL `batch`(?)",
		"BATCH LIMIT 2 SELECT 1", "BATCH ON foo()", "BATCH ON id LIMIT 2 DELETE FROM",
		batch + "; SELECT 1", batch + "; " + batch,
		"/*! SELECT 1 */ " + batch, "/*T![foo] x */ " + batch,
		"", "BATCH", "BATCHES ON id", "batch online", "BATCH LIMITER 1",
		"SELECT 'BATCH ON id'", "/* BATCH LIMIT 1 */ SELECT 1", "# BATCH LIMIT 1",
		"/* unclosed BATCH LIMIT 1", "/*! SELECT 1 */ BATCH ON id", "/*T![foo] x */ BATCH ON id",
		"--no-space\nBATCH LIMIT 1", "SELECT 1; BATCH LIMIT 1 DELETE FROM t",
	} {
		if isBatch(query) {
			t.Errorf("unexpected match for %q", query)
		}
	}
}

func BenchmarkIsBatch(b *testing.B) {
	for _, tc := range []struct {
		name, query string
	}{
		{"ordinary", "SELECT id FROM events WHERE id = ?"},
		{"commented", "/* trace */ SELECT id FROM events WHERE id = ?"},
		{"batch", batch},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				isBatch(tc.query)
			}
		})
	}
}

// Compare the two choices the routing code avoids on the hot path.
func BenchmarkParserCost(b *testing.B) {
	b.Run("ordinaryWithoutFilter", func(b *testing.B) {
		p := parser.New()
		b.ReportAllocs()
		for b.Loop() {
			p.ParseOneStmt("SELECT id FROM events WHERE id = ?", "", "")
		}
	})
	b.Run("batchWithoutPool", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			parser.New().ParseOneStmt(batch, "", "")
		}
	})
}
