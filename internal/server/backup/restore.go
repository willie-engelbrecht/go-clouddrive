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
	"slices"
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

// fileRow is a live file of a space in a snapshot's database.
type fileRow struct {
	path                    string
	size, cipherSize, mtime int64
	blobID, mac, sha        string
	keyVersion              int64
	compression             int // 0 in snapshots from before compression: not checked
}

// RestoreFolder is the folder that RestoreFiles puts files in, for a
// restore on day t.
func RestoreFolder(t time.Time) string { return "Restore " + t.Format("02-01-2006") }

// snapSpace is a space in a snapshot's database.
type snapSpace struct {
	id, owner, keyVersion int64
	name, kind            string
	vault                 bool
}

// snapshotData is what restores need from a snapshot's database.
type snapshotData struct {
	id      string // bucket and snapshot
	spaces  map[int64]*snapSpace
	users   map[int64]string
	members map[int64][]db.CopyMember // by space
	keys    map[int64][]db.CopyKey
	files   map[int64][]fileRow
}

// readSnapshot reads the database of a snapshot. The last one read is kept,
// as the restore page and the restore itself both need it.
func (s *S3) readSnapshot(ctx context.Context, b *bucket, snap string) (*snapshotData, error) {
	id := b.id + "\x00" + snap
	s.mu.Lock()
	d := s.snap
	s.mu.Unlock()
	if d != nil && d.id == id {
		return d, nil
	}
	rc, err := b.getEnc(ctx, "snapshots/"+snap+"/"+dbFile)
	if err != nil {
		return nil, explain(err)
	}
	defer rc.Close()
	zr, err := gzip.NewReader(rc)
	if err != nil {
		return nil, fmt.Errorf("the snapshot's database: %w", err)
	}
	d = &snapshotData{id: id, spaces: map[int64]*snapSpace{}, users: map[int64]string{}, members: map[int64][]db.CopyMember{},
		keys: map[int64][]db.CopyKey{}, files: map[int64][]fileRow{}}
	err = dumpRows(zr, map[string]func(map[string]any){
		"spaces": func(r map[string]any) {
			d.spaces[num(r["id"])] = &snapSpace{id: num(r["id"]), owner: num(r["owner_user_id"]), keyVersion: max(num(r["key_version"]), 1),
				name: str(r["name"]), kind: str(r["kind"]), vault: num(r["vault"]) != 0}
		},
		"users": func(r map[string]any) { d.users[num(r["id"])] = str(r["username"]) },
		"space_members": func(r map[string]any) {
			rec, _ := r["vault_recovery"].([]byte)
			d.members[num(r["space_id"])] = append(d.members[num(r["space_id"])], db.CopyMember{User: num(r["user_id"]), Role: str(r["role"]), Recovery: rec})
		},
		"space_keys": func(r map[string]any) {
			w, _ := r["wrapped_key"].([]byte)
			d.keys[num(r["space_id"])] = append(d.keys[num(r["space_id"])], db.CopyKey{User: num(r["user_id"]), Version: num(r["version"]),
				Wrapped: w, Sealed: num(r["sealed"]) != 0})
		},
		"files": func(r map[string]any) {
			if num(r["deleted"]) != 0 || num(r["is_dir"]) != 0 {
				return
			}
			sid := num(r["space_id"])
			d.files[sid] = append(d.files[sid], fileRow{path: str(r["path"]), size: num(r["size"]), cipherSize: num(r["cipher_size"]),
				mtime: num(r["mtime_ms"]), blobID: str(r["blob_id"]), mac: str(r["content_mac"]), sha: str(r["cipher_sha256"]),
				keyVersion: max(num(r["key_version"]), 1), compression: int(num(r["compression"]))})
		},
	})
	if err != nil {
		return nil, fmt.Errorf("the snapshot's database: %w", explain(err))
	}
	s.mu.Lock()
	s.snap = d
	s.mu.Unlock()
	return d, nil
}

// SpaceChoice is a space of a snapshot that the administrator may restore.
type SpaceChoice struct {
	ID    int64
	Label string
	Files int
	Vault bool
	How   string // where the files go
	OK    bool   // it can be restored
}

// placement says how the files of a snapshot's space are restored: into a
// folder of the space as it is now (cur), or as a new copy of the space.
func placement(ss *snapSpace, spaces []db.SpaceInfo, users map[int64]bool) (cur *db.SpaceInfo, copyIt bool, err error) {
	for i := range spaces {
		if sp := &spaces[i]; sp.ID == ss.id && sp.OwnerID == ss.owner && sp.Kind == ss.kind {
			cur = sp
		}
	}
	switch {
	case cur != nil && !ss.vault:
		return cur, false, nil
	case ss.kind == "personal":
		return nil, false, errors.New("the user no longer exists")
	case !users[ss.owner]:
		return nil, false, errors.New("its owner no longer exists")
	}
	return cur, true, nil
}

// copyName is the name of a restored copy of a space.
func copyName(name string, t time.Time) string {
	return name + " (restored " + t.Format("02-01-2006") + ")"
}

// SnapshotSpaces lists the spaces with files in a snapshot, and how each
// would be restored.
func (s *S3) SnapshotSpaces(ctx context.Context, cfg *db.S3Backup, snap string) ([]SpaceChoice, error) {
	b, err := open(cfg)
	if err != nil {
		return nil, err
	}
	d, err := s.readSnapshot(ctx, b, snap)
	if err != nil {
		return nil, err
	}
	spaces, users, err := s.current(ctx)
	if err != nil {
		return nil, err
	}
	var out []SpaceChoice
	for _, ss := range d.spaces {
		if len(d.files[ss.id]) == 0 {
			continue
		}
		c := SpaceChoice{ID: ss.id, Files: len(d.files[ss.id]), Vault: ss.vault}
		owner := d.users[ss.owner]
		switch {
		case ss.kind == "personal":
			c.Label = owner
		case ss.vault:
			c.Label = fmt.Sprintf("Vault “%s” (of %s)", ss.name, owner)
		default:
			c.Label = fmt.Sprintf("Shared folder “%s” (of %s)", ss.name, owner)
		}
		cur, copyIt, err := placement(ss, spaces, users)
		switch {
		case err != nil:
			c.How = "cannot be restored: " + err.Error()
		case !copyIt:
			c.How, c.OK = "into the folder “"+RestoreFolder(time.Now())+"”", true
		case ss.vault && cur != nil:
			c.How, c.OK = "as a new vault “"+copyName(ss.name, time.Now())+"”, which opens with the vault's password", true
		case ss.vault:
			c.How, c.OK = "deleted since: as a new vault “"+copyName(ss.name, time.Now())+"”, which opens with the password the vault had then", true
		default:
			c.How, c.OK = "deleted since: as a new shared folder “"+copyName(ss.name, time.Now())+"”", true
		}
		out = append(out, c)
	}
	slices.SortFunc(out, func(x, y SpaceChoice) int { return strings.Compare(strings.ToLower(x.Label), strings.ToLower(y.Label)) })
	return out, nil
}

// current returns the spaces and users that exist now.
func (s *S3) current(ctx context.Context) ([]db.SpaceInfo, map[int64]bool, error) {
	spaces, err := s.Store.ListAllSpaces(ctx)
	if err != nil {
		return nil, nil, err
	}
	users := map[int64]bool{}
	err = s.eachInt(ctx, func(id int64) { users[id] = true }, `SELECT id FROM users`)
	return spaces, users, err
}

// RestoreFiles restores the files that a space had in a snapshot, all or
// those below folder. Files of a space that still exists go into a new
// folder "Restore dd-mm-yyyy" of it. A vault, and a shared folder deleted
// since, come back as a new vault or shared folder "Name (restored
// dd-mm-yyyy)" with the same keys, as the server cannot write names into a
// vault. The server cannot read the files: the members' devices download
// and decrypt them like any other file.
func (s *S3) RestoreFiles(ctx context.Context, cfg *db.S3Backup, snap string, spaceID int64, folder string) (string, error) {
	b, err := open(cfg)
	if err != nil {
		return "", err
	}
	if err := b.checkKey(ctx); err != nil {
		return "", explain(err)
	}
	d, err := s.readSnapshot(ctx, b, snap)
	if err != nil {
		return "", err
	}
	ss := d.spaces[spaceID]
	if ss == nil {
		return "", errors.New("the snapshot has no such space")
	}
	folder = strings.Trim(folder, "/")
	if folder != "" && ss.vault {
		return "", errors.New("the server cannot read folder names in a vault, so a vault is always restored whole: leave the folder empty")
	}
	var rows []fileRow
	for _, r := range d.files[spaceID] {
		if folder == "" || r.path == folder || proto.IsUnder(r.path, folder) {
			rows = append(rows, r)
		}
	}
	if len(rows) == 0 {
		return "", errors.New("the snapshot has no files there")
	}
	spaces, users, err := s.current(ctx)
	if err != nil {
		return "", err
	}
	cur, copyIt, err := placement(ss, spaces, users)
	if err != nil {
		return "", err
	}

	// Where the files go: target space, owner, folder, key versions.
	var target, owner int64
	var dest, where string
	versions := map[int64]bool{}
	if !copyIt {
		target, owner = cur.ID, cur.OwnerID
		dest = RestoreFolder(time.Now())
		for i := 2; ; i++ {
			taken, err := s.Store.PathLive(ctx, target, dest)
			if err != nil {
				return "", err
			}
			if !taken {
				break
			}
			dest = fmt.Sprintf("%s (%d)", RestoreFolder(time.Now()), i)
		}
		err = s.eachInt(ctx, func(v int64) { versions[v] = true }, `SELECT DISTINCT version FROM space_keys WHERE space_id=?`, target)
		if err != nil {
			return "", err
		}
		where = fmt.Sprintf("into “%s” of %s", dest, spaceLabel(*cur))
	} else {
		var c *db.SpaceCopy
		if cur != nil {
			// The keys as they are now: the vault opens with its current password.
			if c, err = s.Store.SpaceCopyOf(ctx, cur.ID); err != nil {
				return "", err
			}
		} else {
			c = &db.SpaceCopy{Owner: ss.owner, Vault: ss.vault, KeyVersion: ss.keyVersion, Members: d.members[ss.id], Keys: d.keys[ss.id]}
		}
		c.Name = copyName(ss.name, time.Now())
		for i := 2; slices.ContainsFunc(spaces, func(sp db.SpaceInfo) bool { return sp.Name == c.Name }); i++ {
			c.Name = fmt.Sprintf("%s (%d)", copyName(ss.name, time.Now()), i)
		}
		var members []int64
		if target, members, err = s.Store.CreateSpaceCopy(ctx, c); err != nil {
			return "", err
		}
		owner = c.Owner
		for _, k := range c.Keys {
			versions[k.Version] = true
		}
		if s.NotifyUser != nil {
			defer func() {
				for _, m := range members {
					s.NotifyUser(m)
				}
			}()
		}
		kind := "shared folder"
		if ss.vault {
			kind = "vault"
		}
		where = fmt.Sprintf("into the new %s “%s”", kind, c.Name)
	}
	list, err := b.files(ctx, snap)
	if err != nil {
		return "", explain(err)
	}
	keyOf := map[string]string{}
	for _, k := range list {
		keyOf[path.Base(k)] = k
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
			slog.Error("restore: damaged in the backup", "file", r.blobID, "err", err)
			mu.Lock()
			damaged++
			mu.Unlock()
			return nil
		}
		if err != nil {
			return err
		}
		p := r.path
		if dest != "" {
			p = dest + "/" + p
		}
		_, sq, err := s.Store.CommitUpload(ctx, db.Upload{SpaceID: target, UserID: owner, Path: p,
			Size: r.size, CipherSize: r.cipherSize, MTime: r.mtime, ContentMAC: r.mac, CipherSHA256: r.sha,
			BlobID: rec.ID, VolumeID: vol.ID, KeyVersion: kv(r.keyVersion), Compression: r.compression})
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
		s.Notify(target, seq)
	}
	if err != nil {
		return "", fmt.Errorf("after %d files: %w", restored, err)
	}
	msg := fmt.Sprintf("Restored %d files %s.", restored, where)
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
	err = eachBlob(ctx, s.Store.DB, false, func(f blob) {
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
	msg := fmt.Sprintf("Fetched %d of %d stored files.", len(todo)-damaged, all)
	if n := all - len(todo) - notInBackup; n > 0 {
		msg += fmt.Sprintf(" %d were there already.", n)
	}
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

// dumpRows calls the function of each table in fns with each of its rows
// in a dump written by Dump, by column name. Values are nil (NULL), []byte
// (text and binary values) or string (numbers and times).
func dumpRows(r io.Reader, fns map[string]func(map[string]any)) error {
	return statements(r, func(stmt string) error {
		rest, ok := strings.CutPrefix(stmt, "INSERT INTO `")
		if !ok {
			return nil
		}
		table, rest, _ := strings.Cut(rest, "` (")
		fn := fns[table]
		if fn == nil {
			return nil
		}
		cl, values, ok := strings.Cut(rest, ") VALUES\n")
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
			fn(m)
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
