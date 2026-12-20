// Package backup writes the server database to gzipped SQL files: daily,
// and on demand from the admin UI. A backup restores with
//
//	gunzip -c gocd-db-YYYYMMDD-HHMMSS.sql.gz | mysql -h HOST -u USER -p DB_NAME
//
// Those files cover the database only. S3 makes daily snapshots of both the
// database and the encrypted file contents in S3 storage.
package backup

import (
	"bufio"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const prefix, suffix = "gocd-db-", ".sql.gz"

// Backups makes and lists the backups in Dir, keeping the newest Keep.
type Backups struct {
	DB   *sql.DB
	Dir  string
	Keep int

	mu sync.Mutex // one backup at a time
}

// Info describes one backup file.
type Info struct {
	Name string
	Size int64
	Time time.Time
}

// Run makes a backup whenever the newest one is a day old, until ctx ends.
func (b *Backups) Run(ctx context.Context) {
	for {
		wait := 5 * time.Minute // give a fresh start a moment
		if list, err := b.List(); err == nil && len(list) > 0 {
			if due := list[0].Time.Add(24 * time.Hour); time.Until(due) > wait {
				wait = time.Until(due)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if _, err := b.Now(ctx); err != nil {
			slog.Error("database backup", "err", err)
			select { // do not retry in a tight loop
			case <-ctx.Done():
				return
			case <-time.After(time.Hour):
			}
		}
	}
}

// Now writes a backup and removes the oldest beyond Keep.
func (b *Backups) Now(ctx context.Context) (Info, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := os.MkdirAll(b.Dir, 0o700); err != nil {
		return Info{}, err
	}
	start := time.Now()
	name := prefix + start.UTC().Format("20060102-150405") + suffix
	tmp, err := os.CreateTemp(b.Dir, name+".*.part")
	if err != nil {
		return Info{}, err
	}
	defer os.Remove(tmp.Name())
	zw := gzip.NewWriter(tmp)
	bw := bufio.NewWriterSize(zw, 1<<20)
	err = Dump(ctx, b.DB, bw)
	if err == nil {
		err = bw.Flush()
	}
	if err == nil {
		err = zw.Close()
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return Info{}, err
	}
	final := filepath.Join(b.Dir, name)
	if err := os.Rename(tmp.Name(), final); err != nil {
		return Info{}, err
	}
	fi, err := os.Stat(final)
	if err != nil {
		return Info{}, err
	}
	slog.Info("database backup written", "file", final, "bytes", fi.Size(), "dur", time.Since(start).Round(time.Millisecond))
	b.prune()
	return Info{Name: name, Size: fi.Size(), Time: fi.ModTime()}, nil
}

// List returns the backups, newest first.
func (b *Backups) List() ([]Info, error) {
	entries, err := os.ReadDir(b.Dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Info
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), prefix) || !strings.HasSuffix(e.Name(), suffix) {
			continue
		}
		if fi, err := e.Info(); err == nil {
			out = append(out, Info{Name: e.Name(), Size: fi.Size(), Time: fi.ModTime()})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name > out[j].Name })
	return out, nil
}

// Path returns the file of a listed backup, or "" for any other name.
func (b *Backups) Path(name string) string {
	list, _ := b.List()
	for _, i := range list {
		if i.Name == name {
			return filepath.Join(b.Dir, name)
		}
	}
	return ""
}

func (b *Backups) prune() {
	list, err := b.List()
	if err != nil {
		return
	}
	for i := max(b.Keep, 1); i < len(list); i++ {
		os.Remove(filepath.Join(b.Dir, list[i].Name))
	}
}

// Dump writes every table of the database as SQL: the table definition and
// its rows. It reads all tables in one consistent snapshot.
func Dump(ctx context.Context, db *sql.DB, w io.Writer) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return dump(ctx, tx, w)
}

func dump(ctx context.Context, tx *sql.Tx, w io.Writer) error {
	var tables []string
	rows, err := tx.QueryContext(ctx, `SELECT table_name FROM information_schema.tables
		WHERE table_schema=DATABASE() AND table_type='BASE TABLE' ORDER BY table_name`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			rows.Close()
			return err
		}
		tables = append(tables, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	fmt.Fprintf(w, "-- Go-CloudDrive database backup, %s\n", time.Now().UTC().Format(time.RFC3339))
	fmt.Fprintf(w, "SET NAMES utf8mb4;\nSET FOREIGN_KEY_CHECKS=0;\nSET UNIQUE_CHECKS=0;\nSET time_zone='+00:00';\n\n")
	for _, t := range tables {
		if err := dumpTable(ctx, tx, w, t); err != nil {
			return fmt.Errorf("table %s: %w", t, err)
		}
	}
	_, err = fmt.Fprintf(w, "SET UNIQUE_CHECKS=1;\nSET FOREIGN_KEY_CHECKS=1;\n")
	return err
}

func dumpTable(ctx context.Context, tx *sql.Tx, w io.Writer, table string) error {
	q := "`" + strings.ReplaceAll(table, "`", "``") + "`"
	var name, create string
	if err := tx.QueryRowContext(ctx, "SHOW CREATE TABLE "+q).Scan(&name, &create); err != nil {
		return err
	}
	fmt.Fprintf(w, "DROP TABLE IF EXISTS %s;\n%s;\n\n", q, create)
	if table == "s3_backup" {
		// It holds the key to the bucket. Leaving it out also keeps a restored
		// copy of the server from changing the backups of the original.
		return nil
	}
	rows, err := tx.QueryContext(ctx, "SELECT * FROM "+q)
	if err != nil {
		return err
	}
	defer rows.Close()
	cols, err := rows.ColumnTypes()
	if err != nil {
		return err
	}
	names := make([]string, len(cols))
	numeric := make([]bool, len(cols))
	for i, c := range cols {
		names[i] = "`" + c.Name() + "`"
		switch strings.ToUpper(c.DatabaseTypeName()) {
		case "TINYINT", "SMALLINT", "MEDIUMINT", "INT", "BIGINT", "UNSIGNED TINYINT", "UNSIGNED SMALLINT",
			"UNSIGNED MEDIUMINT", "UNSIGNED INT", "UNSIGNED BIGINT", "DECIMAL", "FLOAT", "DOUBLE", "BIT", "YEAR":
			numeric[i] = true
		}
	}
	head := fmt.Sprintf("INSERT INTO %s (%s) VALUES\n", q, strings.Join(names, ","))
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	n := 0
	var sb strings.Builder
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		if n%200 == 0 {
			if n > 0 {
				sb.WriteString(";\n")
			}
			sb.WriteString(head)
		} else {
			sb.WriteString(",\n")
		}
		sb.WriteByte('(')
		for i, v := range vals {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(literal(v, numeric[i]))
		}
		sb.WriteByte(')')
		n++
		if sb.Len() > 1<<20 {
			if _, err := io.WriteString(w, sb.String()); err != nil {
				return err
			}
			sb.Reset()
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if n > 0 {
		sb.WriteString(";\n")
	}
	sb.WriteString("\n")
	_, err = io.WriteString(w, sb.String())
	return err
}

// literal writes a value as SQL. Text and binary data are hex literals,
// which need no escaping and keep bytes exact.
func literal(v any, numeric bool) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case time.Time:
		return "'" + x.UTC().Format("2006-01-02 15:04:05.000000") + "'"
	case []byte:
		if numeric {
			return string(x)
		}
		if len(x) == 0 {
			return "''"
		}
		return "X'" + hex.EncodeToString(x) + "'"
	case string:
		if numeric {
			return x
		}
		if x == "" {
			return "''"
		}
		return "X'" + hex.EncodeToString([]byte(x)) + "'"
	case bool:
		if x {
			return "1"
		}
		return "0"
	default:
		return fmt.Sprint(x)
	}
}
