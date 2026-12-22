package app

import (
	"crypto/rand"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Each test gets a fresh namespace, including identity sequences. Reopening
// the same DSN exercises recovery without touching any production tables.
func testDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("RDS_TEST_DATABASE_URL")
	if dsn == "" {
		dir, err := filepath.Abs("../../.config")
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, ".postgres", "bot.txt"))
		if err != nil {
			t.Fatal("请启动测试 PostgreSQL 或设置 RDS_TEST_DATABASE_URL")
		}
		u, _ := url.Parse("postgres://rds_bot@127.0.0.1:5432/rds_bot_test?sslmode=disable&connect_timeout=5")
		u.User = url.UserPassword("rds_bot", strings.TrimSpace(strings.TrimPrefix(string(raw), "\ufeff")))
		dsn = u.String()
	}
	u, err := url.Parse(dsn)
	if err != nil || u.Path != "/rds_bot_test" {
		t.Fatal("需要独立的 rds_bot_test 库")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	var nonce [12]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("test_%x", nonce)
	if _, err = db.Exec("CREATE SCHEMA " + schema); err != nil {
		db.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		defer db.Close()
		if _, err := db.Exec("DROP SCHEMA " + schema + " CASCADE"); err != nil {
			t.Error(err)
		}
	})
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}
