package backup

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"go-clouddrive/internal/server/db"
	"go-clouddrive/internal/server/storage"
	"go-clouddrive/internal/shared/gcrypto"
	"go-clouddrive/internal/shared/proto"
)

// Snapshots lists the complete snapshots in the bucket of cfg, newest first.
func (s *S3) Snapshots(ctx context.Context, cfg *db.S3Backup) ([]Snapshot, error) {
	b, err := open(cfg)
	if err != nil {
		return nil, err
	}
	if err := b.checkKey(ctx); err != nil {
		return nil, explain(err)
	}
	if err := b.list(ctx, "snapshots/"); err != nil {
		return nil, explain(err)
	}
	var out []Snapshot
	for _, n := range b.snapshots() {
		t, _ := time.Parse(snapFormat, n)
		out = append(out, Snapshot{Name: n, Time: t, DBSize: b.objects["snapshots/"+n+"/"+dbFile].size})
	}
	return out, nil
}

// Start runs a restore in the background, unless a backup or restore is
// running. fn returns what to tell the administrator.
func (s *S3) Start(fn func(ctx context.Context) (string, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.job != "" {
		return errors.New("a backup or restore is running; try again when it is done")
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.job, s.cancel, s.restoreMsg = "restore", cancel, ""
	go func() {
		defer cancel()
		s.run.Lock()
		s.done.Store(0)
		s.total.Store(0)
		msg, err := fn(ctx)
		s.run.Unlock()
		if err != nil {
			slog.Error("restore", "err", err)
			msg = "The restore failed: " + err.Error()
		} else {
			slog.Info("restore", "result", msg)
		}
		s.mu.Lock()
		s.job, s.cancel, s.restoreMsg, s.restoreErr, s.cache = "", nil, msg, err != nil, nil
		s.mu.Unlock()
	}()
	return nil
}

// fileRow is a file of a space in a snapshot's database.
type fileRow struct {
	path                    string
	size, cipherSize, mtime int64
	blobID, mac, sha        string
	keyVersion              int64
}

// RestoreFolder is the folder that RestoreFiles puts files in, for a
// restore on day t.
func RestoreFolder(t time.Time) string { return "Restore " + t.Format("02-01-2006") }

// RestoreFiles copies the files that a space had in a snapshot, all or
// those below folder, into a new folder "Restore dd-mm-yyyy" of the space.
// The server cannot read them: the members' devices download and decrypt
// them like any other file.
func (s *S3) RestoreFiles(ctx context.Context, cfg *db.S3Backup, snap string, spaceID int64, folder string) (string, error) {
	spaces, err := s.Store.ListAllSpaces(ctx)
	if err != nil {
		return "", err
	}
	var sp *db.SpaceInfo
	for i := range spaces {
		if spaces[i].ID == spaceID {
			sp = &spaces[i]
		}
	}
	switch {
	case sp == nil:
		return "", errors.New("that space no longer exists")
	case sp.Vault:
		return "", errors.New("file names in vaults are encrypted, so the server cannot restore a vault into a folder")
	}
	b, err := open(cfg)
	if err != nil {
		return "", err
	}
	if err := b.checkKey(ctx); err != nil {
		return "", explain(err)
	}

	// The space's files in the snapshot.
	rc, err := b.getEnc(ctx, "snapshots/"+snap+"/"+dbFile)
	if err != nil {
		return "", explain(err)
	}
	defer rc.Close()
	zr, err := gzip.NewReader(rc)
	if err != nil {
		return "", fmt.Errorf("the snapshot's database: %w", err)
	}
	folder = strings.Trim(folder, "/")
	var rows []fileRow
	err = tableRows(zr, "files", func(r map[string]any) error {
		p := str(r["path"])
		if num(r["space_id"]) != spaceID || num(r["deleted"]) != 0 || num(r["is_dir"]) != 0 || (folder != "" && p != folder && !proto.IsUnder(p, folder)) {
			return nil
		}
		rows = append(rows, fileRow{path: p, size: num(r["size"]), cipherSize: num(r["cipher_size"]), mtime: num(r["mtime_ms"]),
			blobID: str(r["blob_id"]), mac: str(r["content_mac"]), sha: str(r["cipher_sha256"]), keyVersion: max(num(r["key_version"]), 1)})
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("the snapshot's database: %w", err)
	}
	if len(rows) == 0 {
		return "", errors.New("the snapshot has no files there")
	}
	list, err := b.files(ctx, snap)
	if err != nil {
		return "", explain(err)
	}
	keyOf := map[string]string{}
	for _, k := range list {
		keyOf[path.Base(k)] = k
	}
	versions := map[int64]bool{}
	err = s.eachInt(ctx, func(v int64) { versions[v] = true }, `SELECT DISTINCT version FROM space_keys WHERE space_id=?`, spaceID)
	if err != nil {
		return "", err
	}

	// A folder name that is not taken yet.
	dest := RestoreFolder(time.Now())
	for i := 2; ; i++ {
		taken, err := s.Store.PathLive(ctx, spaceID, dest)
		if err != nil {
			return "", err
		}
		if !taken {
			break
		}
		dest = fmt.Sprintf("%s (%d)", RestoreFolder(time.Now()), i)
	}

	var todo []fileRow
	var missing, oldKey int
	for _, r := range rows {
		switch {
		case keyOf[r.blobID] == "":
			missing++
		case !versions[r.keyVersion] && !(len(versions) == 0 && r.keyVersion == 1):
			oldKey++ // the space has a newer key, and the old one is gone
		default:
			todo = append(todo, r)
			s.total.Add(gcrypto.CipherSize(r.cipherSize))
		}
	}
	// A space without stored keys (from before key versions) has version 1.
	kv := func(v int64) int64 {
		if len(versions) == 0 {
			return 0
		}
		return v
	}
	var mu sync.Mutex // guards the counts below
	var restored, damaged int
	var seq int64
	err = parallel(ctx, todo, func(ctx context.Context, r fileRow) error {
		vol, err := s.Storage.PickVolume(ctx, r.cipherSize)
		if err != nil {
			return err
		}
		rc, err := b.getEnc(ctx, keyOf[r.blobID])
		if err != nil {
			return explain(err)
		}
		rec, err := s.Storage.Receive(vol, rc, r.cipherSize, r.sha)
		rc.Close()
		if errors.Is(err, storage.ErrHashMismatch) || errors.Is(err, gcrypto.ErrCorrupt) {
			slog.Error("restore: damaged in the backup", "path", r.path, "err", err)
			mu.Lock()
			damaged++
			mu.Unlock()
			return nil
		}
		if err != nil {
			return err
		}
		_, sq, err := s.Store.CommitUpload(ctx, db.Upload{SpaceID: spaceID, UserID: sp.OwnerID, Path: dest + "/" + r.path,
			Size: r.size, CipherSize: r.cipherSize, MTime: r.mtime, ContentMAC: r.mac, CipherSHA256: r.sha,
			BlobID: rec.ID, VolumeID: vol.ID, KeyVersion: kv(r.keyVersion)})
		if err != nil {
			rec.Discard()
			return err
		}
		s.done.Add(gcrypto.CipherSize(r.cipherSize))
		mu.Lock()
		restored++
		seq = max(seq, sq)
		mu.Unlock()
		return nil
	})
	if seq > 0 && s.Notify != nil {
		s.Notify(spaceID, seq)
	}
	if err != nil {
		return "", fmt.Errorf("after %d files: %w", restored, err)
	}
	msg := fmt.Sprintf("Restored %d files into “%s” of %s.", restored, dest, spaceLabel(*sp))
	if n := missing + damaged; n > 0 {
		msg += fmt.Sprintf(" %d files were not in the backup or are damaged there.", n)
	}
	if oldKey > 0 {
		msg += fmt.Sprintf(" %d files were encrypted with a key the space no longer has, after a re-encryption.", oldKey)
	}
	return msg, nil
}

func spaceLabel(sp db.SpaceInfo) string {
	if sp.Kind == "personal" {
		return sp.Owner + "'s files"
	}
	return fmt.Sprintf("the shared folder “%s”", sp.Name)
}

// RestoreMissing fetches every stored file that the database knows and the
// server's volumes lack (after a lost disk, or a database restore) from a
// snapshot.
func (s *S3) RestoreMissing(ctx context.Context, cfg *db.S3Backup, snap string) (string, error) {
	b, err := open(cfg)
	if err != nil {
		return "", err
	}
	if err := b.checkKey(ctx); err != nil {
		return "", explain(err)
	}
	list, err := b.files(ctx, snap)
	if err != nil {
		return "", explain(err)
	}
	have := map[string]bool{}
	for _, k := range list {
		have[k] = true
	}
	var todo []blob
	var all, notInBackup int
	err = eachBlob(ctx, s.Store.DB, func(f blob) {
		all++
		if _, err := os.Stat(f.path); err == nil {
			return
		}
		if !have[f.key] {
			notInBackup++
			return
		}
		todo = append(todo, f)
		s.total.Add(gcrypto.CipherSize(f.size))
	})
	if err != nil {
		return "", err
	}
	var mu sync.Mutex
	damaged := 0
	err = parallel(ctx, todo, func(ctx context.Context, f blob) error {
		rc, err := b.getEnc(ctx, f.key)
		if err != nil {
			return explain(err)
		}
		defer rc.Close()
		dir := filepath.Dir(filepath.Dir(filepath.Dir(f.path)))
		err = storage.WriteBlob(dir, filepath.Base(f.path), rc, f.size, f.sha)
		if errors.Is(err, storage.ErrHashMismatch) || errors.Is(err, gcrypto.ErrCorrupt) {
			slog.Error("restore: damaged in the backup", "file", f.key, "err", err)
			mu.Lock()
			damaged++
			mu.Unlock()
			return nil
		}
		if err == nil {
			s.done.Add(gcrypto.CipherSize(f.size))
		}
		return err
	})
	if err != nil {
		return "", err
	}
	msg := fmt.Sprintf("Fetched %d of %d stored files; the others were there already.", len(todo)-damaged, all)
	if n := notInBackup + damaged; n > 0 {
		msg += fmt.Sprintf(" %d files were not in the backup or are damaged there.", n)
	}
	return msg, nil
}

// RestoreServer puts a snapshot's database in place of this server's, which
// must have no files yet, and then fetches the files. The cloud backup
// settings stay; everything else, including the administrators and their
// passwords, comes from the snapshot.
func (s *S3) RestoreServer(ctx context.Context, cfg *db.S3Backup, snap string) (string, error) {
	var n int
	if err := s.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM files`).Scan(&n); err != nil {
		return "", err
	}
	if n > 0 {
		return "", errors.New("this server has files already; the whole server can only be restored into a new, empty one")
	}
	b, err := open(cfg)
	if err != nil {
		return "", err
	}
	if err := b.checkKey(ctx); err != nil {
		return "", explain(err)
	}
	// Fetch and check all of the database before anything is replaced.
	tmp, err := os.CreateTemp("", "gocd-restore-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	rc, err := b.getEnc(ctx, "snapshots/"+snap+"/"+dbFile)
	if err != nil {
		return "", explain(err)
	}
	zr, err := gzip.NewReader(rc)
	if err == nil {
		_, err = io.Copy(tmp, zr)
	}
	rc.Close()
	if err != nil {
		return "", fmt.Errorf("the snapshot's database: %w", explain(err))
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	if err := s.load(ctx, tmp); err != nil {
		return "", fmt.Errorf("loading the database failed, so it is incomplete now. Empty the database, restart the server and try again: %w", err)
	}
	if err := s.Store.Migrate(ctx); err != nil {
		return "", err
	}
	if err := s.Store.SaveS3Backup(ctx, cfg); err != nil {
		return "", err
	}

	// Volumes whose folder cannot be used here go into the default volume.
	type vol struct {
		id   int64
		path string
	}
	var vols []vol
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT id, path FROM volumes`)
	if err != nil {
		return "", err
	}
	for rows.Next() {
		var v vol
		rows.Scan(&v.id, &v.path)
		vols = append(vols, v)
	}
	rows.Close()
	moved := 0
	for _, v := range vols {
		if storage.PrepareVolume(v.path) == nil {
			continue
		}
		p := filepath.Join(s.DefaultVolume, fmt.Sprintf("restored-volume-%d", v.id))
		if err := storage.PrepareVolume(p); err != nil {
			return "", err
		}
		if _, err := s.Store.DB.ExecContext(ctx, `UPDATE volumes SET path=? WHERE id=?`, p, v.id); err != nil {
			return "", err
		}
		moved++
	}
	msg, err := s.RestoreMissing(ctx, cfg, snap)
	if err != nil {
		return "", fmt.Errorf("the database is restored, but not all files: press Fetch missing files to go on: %w", err)
	}
	msg = "The server is restored from " + snap + ". " + msg + " Sign in with an administrator account of the restored server."
	if moved > 0 {
		msg += fmt.Sprintf(" %d volumes are now folders in %s, because their own folders could not be used.", moved, s.DefaultVolume)
	}
	return msg, nil
}

// load replaces every table of the database by those of a dump written by
// Dump. The statements run on one connection, as the dump sets session
// variables.
func (s *S3) load(ctx context.Context, r io.Reader) error {
	conn, err := s.Store.DB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SET FOREIGN_KEY_CHECKS=0`); err != nil {
		return err
	}
	var tables []string
	rows, err := conn.QueryContext(ctx, `SELECT table_name FROM information_schema.tables WHERE table_schema=DATABASE() AND table_type='BASE TABLE'`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var t string
		rows.Scan(&t)
		tables = append(tables, t)
	}
	rows.Close()
	for _, t := range tables {
		if _, err := conn.ExecContext(ctx, "DROP TABLE `"+strings.ReplaceAll(t, "`", "``")+"`"); err != nil {
			return err
		}
	}
	return statements(r, func(stmt string) error {
		_, err := conn.ExecContext(ctx, stmt)
		return err
	})
}

// statements calls fn with each SQL statement of a dump written by Dump.
// Statements end at a line that ends with ";": text and binary values are
// hex literals, so no value contains a line break or ";".
func statements(r io.Reader, fn func(string) error) error {
	br := bufio.NewReaderSize(r, 1<<20)
	var stmt strings.Builder
	for {
		line, err := br.ReadString('\n')
		if err != nil && err != io.EOF {
			return err
		}
		t := strings.TrimSpace(line)
		if stmt.Len() == 0 && (t == "" || strings.HasPrefix(t, "--")) {
			// nothing
		} else {
			stmt.WriteString(line)
			if strings.HasSuffix(t, ";") {
				if err := fn(stmt.String()); err != nil {
					return err
				}
				stmt.Reset()
			}
		}
		if err == io.EOF {
			if strings.TrimSpace(stmt.String()) != "" {
				return errors.New("the dump ends in the middle of a statement")
			}
			return nil
		}
	}
}

// tableRows calls fn with each row of table in a dump written by Dump, by
// column name. Values are nil (NULL), []byte (text and binary values) or
// string (numbers and times).
func tableRows(r io.Reader, table string, fn func(map[string]any) error) error {
	head := "INSERT INTO `" + table + "` ("
	return statements(r, func(stmt string) error {
		if !strings.HasPrefix(stmt, head) {
			return nil
		}
		cl, values, ok := strings.Cut(stmt[len(head):], ") VALUES\n")
		if !ok {
			return errors.New("unexpected INSERT statement")
		}
		cols := strings.Split(strings.ReplaceAll(cl, "`", ""), ",")
		p := &valueParser{s: values}
		for {
			row, err := p.tuple(len(cols))
			if err != nil {
				return err
			}
			m := make(map[string]any, len(cols))
			for i, c := range cols {
				m[c] = row[i]
			}
			if err := fn(m); err != nil {
				return err
			}
			p.skip(",\n")
			if p.peek() != '(' {
				return nil
			}
		}
	})
}

type valueParser struct {
	s string
	i int
}

func (p *valueParser) peek() byte {
	if p.i < len(p.s) {
		return p.s[p.i]
	}
	return 0
}

func (p *valueParser) skip(chars string) {
	for p.i < len(p.s) && strings.IndexByte(chars, p.s[p.i]) >= 0 {
		p.i++
	}
}

func (p *valueParser) tuple(n int) ([]any, error) {
	if p.peek() != '(' {
		return nil, fmt.Errorf("expected a row at %d", p.i)
	}
	p.i++
	out := make([]any, 0, n)
	for {
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		out = append(out, v)
		switch p.peek() {
		case ',':
			p.i++
		case ')':
			p.i++
			if len(out) != n {
				return nil, errors.New("a row has the wrong number of values")
			}
			return out, nil
		default:
			return nil, fmt.Errorf("unexpected %q at %d", p.peek(), p.i)
		}
	}
}

func (p *valueParser) value() (any, error) {
	rest := p.s[p.i:]
	switch {
	case strings.HasPrefix(rest, "NULL"):
		p.i += 4
		return nil, nil
	case strings.HasPrefix(rest, "X'"):
		end := strings.IndexByte(rest[2:], '\'')
		if end < 0 {
			return nil, errors.New("unterminated value")
		}
		p.i += end + 3
		return hex.DecodeString(rest[2 : 2+end])
	case strings.HasPrefix(rest, "'"):
		end := strings.IndexByte(rest[1:], '\'')
		if end < 0 {
			return nil, errors.New("unterminated value")
		}
		p.i += end + 2
		return []byte(rest[1 : 1+end]), nil
	}
	end := strings.IndexAny(rest, ",)")
	if end <= 0 {
		return nil, fmt.Errorf("bad value at %d", p.i)
	}
	p.i += end
	return rest[:end], nil
}

func str(v any) string {
	switch x := v.(type) {
	case []byte:
		return string(x)
	case string:
		return x
	}
	return ""
}

func num(v any) int64 {
	n, _ := strconv.ParseInt(str(v), 10, 64)
	return n
}

func (s *S3) eachInt(ctx context.Context, fn func(int64), q string, args ...any) error {
	rows, err := s.Store.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			return err
		}
		fn(v)
	}
	return rows.Err()
}
