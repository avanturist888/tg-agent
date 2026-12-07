package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func openTemp(t *testing.T) *DB {
	t.Helper()
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeAll)
	return db
}

func TestSchemaVersion(t *testing.T) {
	db := openTemp(t)
	var v int
	if err := db.Q().QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != Version() {
		t.Fatalf("user_version %d (%v), want %d", v, err, Version())
	}
	// повторное открытие той же базы ничего не ломает
	closeAll()
	if _, err := Open(db.Dir); err != nil {
		t.Fatal(err)
	}
}

func TestNewerSchemaRefused(t *testing.T) {
	db := openTemp(t)
	if _, err := db.Q().Exec("PRAGMA user_version = 999"); err != nil {
		t.Fatal(err)
	}
	closeAll()
	if _, err := Open(db.Dir); err == nil || !strings.Contains(err.Error(), "более новой") {
		t.Fatalf("want newer-schema error, got %v", err)
	}
}

type rec struct {
	N    int    `json:"n"`
	Name string `json:"name,omitempty"`
}

func TestTableEdit(t *testing.T) {
	db := openTemp(t)
	ctx := context.Background()
	tab := NewTable[*rec](TSubscriptions)
	if err := tab.Edit(ctx, db, func(m map[string]*rec) bool {
		m["a"], m["b"] = &rec{N: 1}, &rec{N: 2}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if err := tab.Edit(ctx, db, func(m map[string]*rec) bool {
		m["a"].N = 10
		delete(m, "b")
		return true
	}); err != nil {
		t.Fatal(err)
	}
	all, err := tab.All(ctx, db.Q())
	if err != nil || len(all) != 1 || all["a"].N != 10 {
		t.Fatalf("all = %v, %v", all, err)
	}
	if _, ok, _ := tab.Get(ctx, db.Q(), "b"); ok {
		t.Fatal("b must be deleted")
	}
}

// Edit атомарен: параллельные приращения не теряются (то, чего не давал
// «прочитать файл → записать файл» под мьютексом одного процесса).
func TestTableEditConcurrent(t *testing.T) {
	db := openTemp(t)
	ctx := context.Background()
	tab := NewTable[*rec](TSubscriptions)
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := tab.Edit(ctx, db, func(m map[string]*rec) bool {
				if m["x"] == nil {
					m["x"] = &rec{}
				}
				m["x"].N++
				return true
			}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	r, _, err := tab.Get(ctx, db.Q(), "x")
	if err != nil || r.N != 20 {
		t.Fatalf("n = %v, %v", r, err)
	}
}

func TestKV(t *testing.T) {
	db := openTemp(t)
	ctx := context.Background()
	var v rec
	if ok, err := GetKV(ctx, db.Q(), KeyAccount, &v); ok || err != nil {
		t.Fatal(ok, err)
	}
	if err := PutKV(ctx, db.Q(), KeyAccount, rec{N: 5}); err != nil {
		t.Fatal(err)
	}
	if ok, err := GetKV(ctx, db.Q(), KeyAccount, &v); !ok || err != nil || v.N != 5 {
		t.Fatal(ok, err, v)
	}
}

func count(t *testing.T, db *DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.Q().QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// База схемы 1 с захватом, чей процесс умер (мог уже отправить): после
// перехода на схему 2 это попытка, а не первая отправка.
func TestMigrateKeepsClaimAsAttempt(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(closeAll)
	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(dir, FileName)))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{migrations[0],
		`INSERT INTO drafts(id, status, expires, sender_pid, sender_since, body) VALUES('a', 'approved', 0, 999999, 1, '{"id":"a"}')`,
		`INSERT INTO drafts(id, status, expires, body) VALUES('b', 'approved', 0, '{"id":"b"}')`,
		`PRAGMA user_version = 1`} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	raw.Close()
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, "SELECT send_attempts FROM drafts WHERE id = 'a'"); n != 1 {
		t.Fatalf("захват схемы 1: попыток %d", n)
	}
	if n := count(t, db, "SELECT send_attempts FROM drafts WHERE id = 'b'"); n != 0 {
		t.Fatalf("без захвата: попыток %d", n)
	}
}

// Паника внутри транзакции (её ловят выше) не оставляет базу запертой для
// записи.
func TestWritePanicReleases(t *testing.T) {
	t.Cleanup(closeAll)
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() { _ = recover() }()
		_ = db.Write(context.Background(), func(tx *sql.Tx) error {
			if _, err := tx.Exec("INSERT INTO kv(key, value, updated) VALUES('a', '1', 0)"); err != nil {
				t.Fatal(err)
			}
			panic("сбой")
		})
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("INSERT INTO kv(key, value, updated) VALUES('b', '2', 0)")
		return err
	}); err != nil {
		t.Fatalf("после паники запись не идёт: %v", err)
	}
	if count(t, db, "SELECT count(*) FROM kv WHERE key = 'a'") != 0 {
		t.Fatal("запись паникнувшей транзакции осталась")
	}
}
