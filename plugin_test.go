package tidbbatch

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	driver "github.com/go-sql-driver/mysql"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const batch = "BATCH ON created_at LIMIT 2 DELETE FROM events WHERE created_at < ?"

func openMock(t *testing.T, prepare bool) (*gorm.DB, sqlmock.Sqlmock) {
	t.Helper()
	pool, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		pool.Close()
	})
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: pool, SkipInitializeWithVersion: true}),
		&gorm.Config{PrepareStmt: prepare, Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Use(Plugin{}); err != nil {
		t.Fatal(err)
	}
	return db, mock
}

func TestPrefix(t *testing.T) {
	for _, query := range []string{
		batch, "batch limit 5 UPDATE t SET x=1", " BaTcH\nON t.id LIMIT 10 DELETE FROM t",
		"/* trace */ -- caller\n# another\nBATCH/* split */LIMIT 2 INSERT INTO t SELECT * FROM s",
		"BATCH ON id LIMIT 1 DRY RUN QUERY REPLACE INTO t SELECT * FROM s",
	} {
		if !isBatch(query) {
			t.Errorf("missed %q", query)
		}
	}
	for _, query := range []string{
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

func TestPrepareReuseAroundBatch(t *testing.T) {
	db, mock := openMock(t, true)
	const ordinary = "UPDATE events SET active = ?"
	stmt := mock.ExpectPrepare(ordinary)
	stmt.ExpectExec().WithArgs(true).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(batch).WithArgs("2025-01-05").WillReturnResult(sqlmock.NewResult(0, 0))
	stmt.ExpectExec().WithArgs(false).WillReturnResult(sqlmock.NewResult(0, 1))
	if err := db.Exec(ordinary, true).Error; err != nil {
		t.Fatal(err)
	}
	result := db.Exec(batch, "2025-01-05")
	if result.Error != nil || result.Statement.ConnPool != db.Statement.ConnPool {
		t.Fatalf("batch error %v or pool not restored", result.Error)
	}
	if err := result.Exec(ordinary, false).Error; err != nil {
		t.Fatal(err)
	}
}

func TestSessionAndJobStatus(t *testing.T) {
	for _, global := range []bool{true, false} {
		t.Run(fmt.Sprintf("global=%t", global), func(t *testing.T) {
			db, mock := openMock(t, global)
			session := db.Session(&gorm.Session{PrepareStmt: true})
			mock.ExpectQuery(batch).WithArgs(42).WillReturnRows(
				sqlmock.NewRows([]string{"number of jobs", "job status"}).AddRow(2, "all succeeded"))
			var status struct {
				Jobs   int    `gorm:"column:number of jobs"`
				Status string `gorm:"column:job status"`
			}
			if err := session.Raw(batch, 42).Scan(&status).Error; err != nil {
				t.Fatal(err)
			}
			if status.Jobs != 2 || status.Status != "all succeeded" {
				t.Fatalf("unexpected result %+v", status)
			}
		})
	}
}

func TestRejectTransaction(t *testing.T) {
	for _, prepare := range []bool{true, false} {
		db, mock := openMock(t, prepare)
		mock.ExpectBegin()
		mock.ExpectRollback()
		err := db.Transaction(func(tx *gorm.DB) error {
			return tx.Exec(batch, 3).Error
		})
		if !errors.Is(err, ErrInTransaction) {
			t.Fatalf("prepare=%t got %v", prepare, err)
		}
	}
}

func TestNoRetry(t *testing.T) {
	db, mock := openMock(t, true)
	unsupported := &driver.MySQLError{Number: 1295}
	mock.ExpectPrepare("OTHER COMMAND").WillReturnError(unsupported)
	if err := db.Exec("OTHER COMMAND").Error; !errors.Is(err, unsupported) {
		t.Fatal(err)
	}
	mock.ExpectExec(batch).WithArgs(5).WillReturnError(unsupported)
	result := db.Exec(batch, 5)
	if !errors.Is(result.Error, unsupported) || result.Statement.ConnPool != db.Statement.ConnPool {
		t.Fatalf("lost error or original pool: %v", result.Error)
	}
}

func TestDryRunAndContext(t *testing.T) {
	db, _ := openMock(t, true)
	result := db.Session(&gorm.Session{DryRun: true}).Exec(batch, 6)
	if result.Error != nil || result.Statement.SQL.String() != batch {
		t.Fatalf("unexpected dry run: %v", result.Error)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := db.WithContext(ctx).Exec(batch, 7).Error; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestConcurrentRouting(t *testing.T) {
	db, mock := openMock(t, true)
	mock.MatchExpectationsInOrder(false)
	const ordinary = "DELETE FROM events WHERE id = ?"
	stmt := mock.ExpectPrepare(ordinary)
	const workers = 16
	for i := range workers {
		mock.ExpectExec(batch).WithArgs(i).WillReturnResult(sqlmock.NewResult(0, 0))
		stmt.ExpectExec().WithArgs(i).WillReturnResult(sqlmock.NewResult(0, 1))
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	// A single physical connection keeps driver-level statement counts deterministic.
	pool.SetMaxOpenConns(1)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, query := range []string{batch, ordinary} {
				if err := db.Exec(query, i).Error; err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
}

func TestNamedArguments(t *testing.T) {
	db, mock := openMock(t, false)
	mock.ExpectExec(batch).WithArgs("today").WillReturnResult(sqlmock.NewResult(0, 0))
	if err := db.Exec("BATCH ON created_at LIMIT 2 DELETE FROM events WHERE created_at < @cutoff",
		sql.Named("cutoff", "today")).Error; err != nil {
		t.Fatal(err)
	}
}
