// Command demo compares the same parameterized DELETE with and without the
// plugin. It owns only the randomly named table it successfully creates.
package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	driver "github.com/go-sql-driver/mysql"
	tidbbatch "github.com/nizheming/gorm-tidb-batch"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func main() {
	log.SetFlags(0)
	if err := run(os.Getenv("TIDB_DSN")); err != nil {
		log.Fatal(err)
	}
}

// Count GORM's calls into database/sql. The demo runs sequentially.
type observedDB struct {
	*sql.DB
	prepares int
}

func (db *observedDB) GetDBConn() (*sql.DB, error) { return db.DB, nil }

func (db *observedDB) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	db.prepares++
	return db.DB.PrepareContext(ctx, query)
}

func run(dsn string) (err error) {
	if dsn == "" {
		return errors.New("set TIDB_DSN to a disposable TiDB database (see README)")
	}
	cfg, err := driver.ParseDSN(dsn)
	if err != nil || cfg.DBName == "" || cfg.MultiStatements {
		return errors.New("use a valid DSN with a database name and multiStatements disabled")
	}
	cfg.InterpolateParams = true
	connector, err := driver.NewConnector(cfg)
	if err != nil {
		return err
	}
	pool := &observedDB{DB: sql.OpenDB(connector)}
	defer pool.Close()
	pool.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var version string
	var autocommit bool
	if err := pool.QueryRowContext(ctx, "SELECT SUBSTRING_INDEX(TIDB_VERSION(), CHAR(10), 1), @@autocommit").Scan(&version, &autocommit); err != nil {
		return fmt.Errorf("check TiDB connection: %w", err)
	}
	if !autocommit {
		return errors.New("enable autocommit before running the demo")
	}
	fmt.Printf("%s | PrepareStmt=true | interpolateParams=true\n", version)

	table := "gorm_batch_demo_" + rand.Text()[:12]
	// Only the generated identifier is interpolated here. All cutoff values
	// in the example are bound parameters.
	if _, err := pool.ExecContext(ctx, "CREATE TABLE "+table+
		" (id INT PRIMARY KEY, create_time DATETIME NOT NULL, INDEX(create_time))"); err != nil {
		return err
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		if _, dropErr := pool.ExecContext(cleanup, "DROP TABLE "+table); dropErr != nil {
			err = errors.Join(err, fmt.Errorf("cleanup %s: %w", table, dropErr))
		} else {
			fmt.Println("Cleanup OK")
		}
	}()
	if _, err := pool.ExecContext(ctx, "INSERT INTO "+table+" VALUES "+
		"(1,'2025-01-01'),(2,'2025-01-02'),(3,'2025-01-03'),(4,'2025-01-04'),(5,'2025-01-05')"); err != nil {
		return err
	}

	db, err := gorm.Open(mysql.New(mysql.Config{Conn: pool}), &gorm.Config{
		PrepareStmt: true, Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return err
	}
	db = db.WithContext(ctx)
	cutoff := "2025-01-05 00:00:00"
	body := "DELETE FROM " + table + " WHERE create_time < ?"
	batch := "BATCH ON create_time LIMIT 2 " + body
	count := func(want int) error {
		var got int
		if err := pool.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&got); err != nil {
			return err
		}
		if got != want {
			return fmt.Errorf("found %d rows, want %d", got, want)
		}
		return nil
	}

	err = db.Exec(batch, cutoff).Error
	var mysqlErr *driver.MySQLError
	if !errors.As(err, &mysqlErr) || mysqlErr.Number != 1295 {
		return fmt.Errorf("expected TiDB error 1295 before registration, got %v", err)
	}
	if err := count(5); err != nil {
		return err
	}
	fmt.Println("1. Without plugin   | expected error 1295 | 5 rows unchanged")

	if err := db.Use(tidbbatch.Plugin{}); err != nil {
		return err
	}
	before := pool.prepares
	var preview string
	// Exercise a quoted identifier adjacent to ON that the old prefix check missed.
	if err := db.Raw("BATCH ON`create_time` LIMIT 2 DRY RUN QUERY "+body, cutoff).Scan(&preview).Error; err != nil {
		return err
	}
	if err := count(5); err != nil {
		return err
	}
	fmt.Printf("2. DRY RUN QUERY    | %s\n", preview)

	if err := db.Exec(batch, cutoff).Error; err != nil {
		return err
	}
	if err := count(1); err != nil {
		return err
	}
	if pool.prepares != before {
		return errors.New("GORM prepared a BATCH statement")
	}
	fmt.Println("3. With plugin      | 0 prepares | 5 → 1 rows")

	for _, id := range []int{5, 1} {
		var n int
		if err := db.Raw("SELECT COUNT(*) FROM "+table+" WHERE id = ?", id).Scan(&n).Error; err != nil {
			return err
		}
		if (id == 5 && n != 1) || (id == 1 && n != 0) {
			return fmt.Errorf("unexpected count %d for id %d", n, id)
		}
	}
	if pool.prepares-before != 1 {
		return fmt.Errorf("ordinary SQL prepared %d times, want 1", pool.prepares-before)
	}
	fmt.Println("4. Ordinary SELECT  | 2 calls, 1 prepare | only id=5 remains")
	return nil
}
