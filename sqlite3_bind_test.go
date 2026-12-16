//go:build cgo

package sqlite3

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestBindTextReuse(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stmt, err := db.Prepare("SELECT typeof(?1),CAST(?1 AS BLOB),typeof(?2),length(?2)")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	for _, text := range []string{"", "a\x00世界", strings.Repeat("xy", 8192), "tail", ""} {
		var kind, blobKind string
		var data []byte
		var size int
		if err := stmt.QueryRow(text, []byte{}).Scan(&kind, &data, &blobKind, &size); err != nil {
			t.Fatal(err)
		}
		if kind != "text" || !bytes.Equal(data, []byte(text)) || blobKind != "blob" || size != 0 {
			t.Fatalf("text %q (%d bytes), blob %q (%d bytes)", kind, len(data), blobKind, size)
		}
	}
}

func TestExecBindingOrdinals(t *testing.T) {
	conn, err := (&SQLiteDriver{}).Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	c := conn.(*SQLiteConn)
	if _, err := c.Exec("CREATE TABLE entries(a,b)", nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query string
		args  []driver.NamedValue
	}{
		{"INSERT INTO entries VALUES (?2,?1)", []driver.NamedValue{{Ordinal: 1, Value: "b"}, {Ordinal: 2, Value: "a"}}},
		{"INSERT INTO entries VALUES (?,?)", []driver.NamedValue{{Ordinal: 9, Value: "c"}, {Ordinal: 6, Value: "d"}}},
		{"INSERT INTO entries VALUES (?,@v)", []driver.NamedValue{{Ordinal: 1, Value: "e"}, {Ordinal: 2, Name: "v", Value: "f"}}},
		{"INSERT INTO entries VALUES (?,?); INSERT INTO entries VALUES (?,?)", []driver.NamedValue{{Ordinal: 1, Value: "g"}, {Ordinal: 2, Value: "h"}, {Ordinal: 3, Value: "i"}, {Ordinal: 4, Value: "j"}}},
	} {
		before := append([]driver.NamedValue(nil), tc.args...)
		if _, err := c.ExecContext(context.Background(), tc.query, tc.args); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(tc.args, before) {
			t.Fatalf("changed caller arguments for %s", tc.query)
		}
	}
	rows, err := c.Query("SELECT group_concat(a || b, '') FROM (SELECT * FROM entries ORDER BY rowid)", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	values := make([]driver.Value, 1)
	if err := rows.Next(values); err != nil {
		t.Fatal(err)
	}
	if values[0] != "abcdefghij" {
		t.Fatalf("bound values %v", values)
	}
}

func TestBindNamedPrefixes(t *testing.T) {
	conn, err := (&SQLiteDriver{}).Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Put :n second so its SQLite index differs from the caller's ordinal.
	stmt, err := conn.Prepare("SELECT @n, :n, $n, ?4, :n")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	args := []driver.NamedValue{{Name: "n", Ordinal: 1}, {Ordinal: 4, Value: "pos"}}
	for _, v := range []string{"named", "next"} {
		args[0].Value = v
		rows, err := stmt.(*SQLiteStmt).QueryContext(context.Background(), args)
		if err != nil {
			t.Fatal(err)
		}
		dst := make([]driver.Value, 5)
		if err := rows.Next(dst); err != nil {
			t.Fatal(err)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(dst, []driver.Value{v, v, v, "pos", v}) {
			t.Fatalf("got %v", dst)
		}
		if args[0].Ordinal != 1 {
			t.Fatalf("changed named argument ordinal to %d", args[0].Ordinal)
		}
	}
}

func TestBindTextLimitRecovery(t *testing.T) {
	conn, err := (&SQLiteDriver{}).Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	c := conn.(*SQLiteConn)
	if _, err := c.Exec("CREATE TABLE items(name TEXT)", nil); err != nil {
		t.Fatal(err)
	}
	stmt, err := c.Prepare("INSERT INTO items VALUES (?)")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	if c.SetLimit(SQLITE_LIMIT_LENGTH, 128) < 0 {
		t.Skip("no run-time limits")
	}
	if _, err := stmt.Exec([]driver.Value{strings.Repeat("a", 256)}); err == nil {
		t.Fatal("accepted oversized text")
	} else if e, ok := err.(Error); !ok || e.Code != ErrTooBig {
		t.Fatalf("unexpected error %v", err)
	}
	if _, err := stmt.Exec([]driver.Value{"ok"}); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkBindPositional(b *testing.B) {
	benchmarkBind(b, false)
}

func BenchmarkBindBatchTime(b *testing.B) {
	benchmarkBind(b, true)
}

func benchmarkBind(b *testing.B, timestamps bool) {
	conn, err := (&SQLiteDriver{}).Open(":memory:")
	if err != nil {
		b.Fatal(err)
	}
	defer conn.Close()
	const width = 512
	stmt, err := conn.Prepare("SELECT ?" + strings.Repeat(",?", width-1))
	if err != nil {
		b.Fatal(err)
	}
	defer stmt.Close()
	args := make([]driver.NamedValue, width)
	now := time.Unix(1700000000, 123456789).UTC()
	for i := range args {
		args[i] = driver.NamedValue{Ordinal: i + 1, Value: int64(i)}
		if timestamps {
			args[i].Value = now
		} else if i%4 == 1 {
			args[i].Value = "symbol\x00name"
		}
	}
	s := stmt.(*SQLiteStmt)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.bind(args); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkQueryPositional(b *testing.B) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	const width = 512
	query := "SELECT 1 WHERE 0 IN (?" + strings.Repeat(",?", width-1) + ")"
	args := make([]interface{}, width)
	for i := range args {
		args[i] = int64(i)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var got int
		if err := db.QueryRow(query, args...).Scan(&got); err != nil || got != 1 {
			b.Fatalf("query returned %d, err=%v", got, err)
		}
	}
}

func TestBindRepeatedTimes(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stmt, err := db.Prepare("SELECT ?, ?, ?, ?, ?, ?")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	for _, now := range []time.Time{{}, time.Unix(1700000000, 123456789).UTC()} {
		otherZone := now.In(time.FixedZone("offset", 5*3600+1800))
		later := now.Add(time.Second)
		var got [6]string
		err := stmt.QueryRow(now, "gap", now, otherZone, later, now).Scan(&got[0], &got[1], &got[2], &got[3], &got[4], &got[5])
		if err != nil {
			t.Fatal(err)
		}
		format := SQLiteTimestampFormats[0]
		text := now.Format(format)
		want := [6]string{text, "gap", text, otherZone.Format(format), later.Format(format), text}
		if got != want {
			t.Fatalf("bound times %q, want %q", got, want)
		}
	}
}

func TestQueryBindingOrdinals(t *testing.T) {
	conn, err := (&SQLiteDriver{}).Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, tc := range []struct {
		query string
		args  []driver.NamedValue
	}{
		{"SELECT ?2, ?1", []driver.NamedValue{{Ordinal: 1, Value: "b"}, {Ordinal: 2, Value: "a"}}},
		{"SELECT ?, ?", []driver.NamedValue{{Ordinal: 7, Value: "a"}, {Ordinal: 3, Value: "b"}}},
		{"SELECT ?; SELECT ?2, ?1", []driver.NamedValue{{Ordinal: 1, Value: "skip"}, {Ordinal: 2, Value: "b"}, {Ordinal: 3, Value: "a"}}},
		{"SELECT 1; SELECT @x, ?", []driver.NamedValue{{Name: "x", Ordinal: 1, Value: "a"}, {Ordinal: 2, Value: "b"}}},
	} {
		before := append([]driver.NamedValue(nil), tc.args...)
		rows, err := conn.(*SQLiteConn).QueryContext(context.Background(), tc.query, tc.args)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]driver.Value, 2)
		err = rows.Next(got)
		if closeErr := rows.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if err != nil || got[0] != "a" || got[1] != "b" || !reflect.DeepEqual(tc.args, before) {
			t.Fatalf("%s: got %v, err=%v, args=%v", tc.query, got, err, tc.args)
		}
	}
}
