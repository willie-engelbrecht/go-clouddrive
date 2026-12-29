package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go-clouddrive/internal/server/backup"
	"go-clouddrive/internal/server/db"
	"go-clouddrive/internal/shared/gcrypto"
)

type backupsPage struct {
	// Database backups on the server itself.
	Backups    []backup.Info
	BackupDir  string // "" when they are off
	BackupKeep int
	BackupErr  string

	// Cloud backup: what is in use...
	Saved   bool
	Enabled bool
	LimitGB float64
	LastOK  sql.NullTime
	State   *backup.State // of the last backup, nil = none
	Status  backup.Status
	// Followed: the page followed a running backup, so it says how it ended.
	Followed bool
	// ...and what the form shows, which may have just been refused.
	S3      *db.S3Backup
	B2      bool
	DailyAt string // HH:MM
	Zone    string // the server's time zone
	Key     string // the backup key, when it is to be shown
	NewKey  bool   // it was just made
}

// backupTile is what the dashboard shows about the cloud backup.
type backupTile struct {
	Saved, Enabled bool
	Snapshots      int
	LastOK         sql.NullTime
	Status         backup.Status
}

func (a *Admin) backupTile(ctx context.Context) (*backupTile, error) {
	saved, err := a.Store.GetS3Backup(ctx)
	if err != nil || saved == nil {
		return &backupTile{}, err
	}
	t := &backupTile{Saved: true, Enabled: saved.Enabled, LastOK: saved.LastOK, Status: a.S3.Status()}
	var st backup.State
	if saved.State != "" && json.Unmarshal([]byte(saved.State), &st) == nil {
		t.Snapshots = len(st.Snapshots)
	}
	return t, nil
}

func (a *Admin) backups(w http.ResponseWriter, r *http.Request) {
	a.renderBackups(w, r, nil, "")
}

// renderBackups shows the page. With form, its settings were refused
// because of problem; the form keeps what was entered, except the secret.
func (a *Admin) renderBackups(w http.ResponseWriter, r *http.Request, form *db.S3Backup, problem string) {
	var out backupsPage
	if a.Backups != nil {
		out.BackupDir, out.BackupKeep = a.Backups.Dir, a.Backups.Keep
		var err error
		if out.Backups, err = a.Backups.List(); err != nil {
			out.BackupErr = err.Error()
		}
	}
	saved, err := a.Store.GetS3Backup(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out.Status = a.S3.Status()
	out.Followed = r.URL.Query().Get("followed") == "backup"
	out.S3 = &db.S3Backup{Enabled: true, Schedule: "daily", DailyAt: 120, Folder: "go-clouddrive", Keep: 7, LimitGB: 10}
	out.B2 = true
	if saved != nil {
		out.Saved, out.Enabled, out.LimitGB, out.LastOK = true, saved.Enabled, saved.LimitGB, saved.LastOK
		if saved.State != "" {
			out.State = &backup.State{}
			if err := json.Unmarshal([]byte(saved.State), out.State); err != nil {
				out.State = nil
			}
		}
		out.S3, out.B2 = saved, isB2(saved.Endpoint)
	}
	if k, ok := r.Context().Value(keyCtx{}).(keyShown); ok {
		out.Key, out.NewKey = k.key, k.newKey
	}
	if form != nil {
		out.S3, out.B2 = form, r.FormValue("provider") == "b2"
		q := r.URL.Query()
		q.Set("err", problem)
		r.URL.RawQuery = q.Encode()
	}
	out.DailyAt = fmt.Sprintf("%02d:%02d", out.S3.DailyAt/60, out.S3.DailyAt%60)
	out.Zone = time.Now().Format("MST, UTC-07:00")
	a.render(w, r, "backups", "Backups", out)
}

// renderKey shows the page with the backup key on it; newKey says it was
// just made. The page is not stored by the browser.
func (a *Admin) renderKey(w http.ResponseWriter, r *http.Request, key string, newKey bool) {
	w.Header().Set("Cache-Control", "no-store")
	r = r.WithContext(context.WithValue(r.Context(), keyCtx{}, keyShown{key, newKey}))
	a.renderBackups(w, r, nil, "")
}

type keyCtx struct{}
type keyShown struct {
	key    string
	newKey bool
}

func (a *Admin) showKey(w http.ResponseWriter, r *http.Request) {
	cfg, err := a.Store.GetS3Backup(r.Context())
	if err != nil || cfg == nil {
		back(w, r, "/admin/backups", errors.New("the cloud backup is not set up"), "")
		return
	}
	a.renderKey(w, r, cfg.BackupKey, false)
}

func (a *Admin) backupNow(w http.ResponseWriter, r *http.Request) {
	if a.Backups == nil {
		back(w, r, "/admin/backups", errors.New("backups are turned off (BACKUP_DIR is empty)"), "")
		return
	}
	info, err := a.Backups.Now(r.Context())
	back(w, r, "/admin/backups", err, "Backup written: "+info.Name)
}

func (a *Admin) downloadBackup(w http.ResponseWriter, r *http.Request) {
	p := ""
	if a.Backups != nil {
		p = a.Backups.Path(r.PathValue("name"))
	}
	if p == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+r.PathValue("name")+`"`)
	http.ServeFile(w, r, p)
}

func (a *Admin) runS3(w http.ResponseWriter, r *http.Request) {
	a.S3.Ask()
	back(w, r, "/admin/backups", nil, "") // the page shows the running backup
}

// saveS3 stores the cloud backup settings after testing them.
func (a *Admin) saveS3(w http.ResponseWriter, r *http.Request) {
	s, err := s3Form(r)
	old, derr := a.Store.GetS3Backup(r.Context())
	if err == nil {
		err = derr
	}
	newKey := false
	if err == nil && s.BackupKey == "" {
		if old != nil && old.BackupKey != "" {
			s.BackupKey = old.BackupKey
		} else {
			s.BackupKey, newKey = gcrypto.NewBackupKey(), true
		}
	}
	if err == nil && s.SecretKey == "" {
		if old == nil || old.AccessKey != s.AccessKey {
			err = errors.New("enter the secret key that belongs to this key ID")
		} else {
			s.SecretKey = old.SecretKey
		}
	}
	if err == nil && s.Enabled { // turning it off must work without the storage
		ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
		err = backup.Check(ctx, s)
		cancel()
	}
	if err == nil {
		err = a.Store.SaveS3Backup(r.Context(), s)
	}
	if err != nil {
		s.BackupKey = r.FormValue("backup_key") // never one that was made or saved
		a.renderBackups(w, r, s, "Not saved: "+err.Error())
		return
	}
	a.S3.Reset()
	if newKey {
		a.renderKey(w, r, s.BackupKey, true)
		return
	}
	msg := "Saved. The cloud backup is turned off."
	if s.Enabled {
		msg = "Saved: the bucket works. The first backup starts within a minute."
		if cur, err := a.Store.GetS3Backup(r.Context()); err == nil && cur != nil && cur.LastOK.Valid {
			msg = "Saved: the bucket works."
		}
	}
	back(w, r, "/admin/backups", nil, msg)
}

var (
	bucketName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]{1,61}[a-zA-Z0-9]$`)
	folderName = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]*(/[A-Za-z0-9_-][A-Za-z0-9._-]*)*$`)
	regionHost = regexp.MustCompile(`^s3\.([a-z0-9-]+)\.(backblazeb2|amazonaws)\.com$`)
)

func validKey(k *string) bool {
	n, ok := gcrypto.NormalizeBackupKey(*k)
	*k = n
	return ok
}

func isB2(endpoint string) bool { return strings.HasSuffix(endpoint, ".backblazeb2.com") }

// s3Form reads the settings form. The settings are returned with an error
// too, to show the form again.
func s3Form(r *http.Request) (*db.S3Backup, error) {
	v := func(name string) string { return strings.TrimSpace(r.FormValue(name)) }
	s := &db.S3Backup{
		Enabled: v("schedule") != "off", Schedule: v("schedule"), BackupKey: v("backup_key"), Endpoint: v("endpoint"), Region: v("region"), Bucket: v("bucket"),
		Folder: strings.Trim(v("folder"), "/"), AccessKey: v("access_key"), SecretKey: v("secret_key"),
	}
	var kerr, lerr error
	s.Keep, kerr = strconv.Atoi(v("keep"))
	s.LimitGB, lerr = strconv.ParseFloat(v("limit_gb"), 64)
	at, terr := time.Parse("15:04", v("daily_at"))
	s.DailyAt = at.Hour()*60 + at.Minute()
	if s.Schedule == "off" {
		s.Schedule = "daily"
	}
	switch {
	case s.Schedule != "daily" && s.Schedule != "continuous":
		return s, errors.New("choose when to back up")
	case terr != nil:
		s.DailyAt = 120
		return s, errors.New("enter the time of day as HH:MM")
	case s.BackupKey != "" && !validKey(&s.BackupKey):
		return s, errors.New("that is not a backup key: it has 32 letters and digits, in groups of four")
	case kerr != nil || s.Keep < 1 || s.Keep > 365:
		return s, errors.New("keep between 1 and 365 snapshots")
	case lerr != nil || s.LimitGB < 0 || math.IsNaN(s.LimitGB) || math.IsInf(s.LimitGB, 0):
		s.LimitGB = 0
		return s, errors.New("invalid storage limit")
	case !bucketName.MatchString(s.Bucket):
		return s, errors.New("invalid bucket name")
	case !folderName.MatchString(s.Folder):
		return s, errors.New("the folder needs a name of letters, digits, - and _")
	case s.AccessKey == "":
		return s, errors.New("enter the key ID")
	}
	ep := s.Endpoint
	if !strings.Contains(ep, "://") {
		ep = "https://" + ep
	}
	u, err := url.Parse(ep)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.User != nil {
		return s, fmt.Errorf("invalid endpoint %q: enter the host name only, such as s3.eu-central-003.backblazeb2.com", s.Endpoint)
	}
	s.Endpoint = u.Scheme + "://" + strings.ToLower(u.Host)
	if m := regionHost.FindStringSubmatch(strings.ToLower(u.Host)); m != nil {
		s.Region = m[1] // the endpoint names it
	} else if r.FormValue("provider") == "b2" {
		return s, errors.New("that is not a Backblaze endpoint; the bucket's page on Backblaze shows it, such as s3.eu-central-003.backblazeb2.com")
	}
	if s.Region == "" {
		s.Region = "us-east-1" // what storage without regions expects
	}
	return s, nil
}

// ---- restore ----

type restorePage struct {
	Snapshots []backup.Snapshot
	ListErr   string
	Snapshot  string               // chosen
	Spaces    []backup.SpaceChoice // of the chosen snapshot
	SpacesErr string
	Empty     bool // the server has no files: it can be restored as a whole
	Status    backup.Status
}

var snapName = regexp.MustCompile(`^\d{8}-\d{6}$`)

func (a *Admin) restorePage(w http.ResponseWriter, r *http.Request) {
	cfg, err := a.Store.GetS3Backup(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if cfg == nil {
		back(w, r, "/admin/backups", errors.New("set up the cloud backup first: enter the bucket and the backup key it was made with"), "")
		return
	}
	out := restorePage{Status: a.S3.Status()}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	if out.Snapshots, err = a.S3.Snapshots(ctx, cfg); err != nil {
		out.ListErr = err.Error()
	}
	out.Snapshot = r.URL.Query().Get("snapshot")
	if !slices.ContainsFunc(out.Snapshots, func(s backup.Snapshot) bool { return s.Name == out.Snapshot }) {
		out.Snapshot = ""
		if len(out.Snapshots) > 0 {
			out.Snapshot = out.Snapshots[0].Name
		}
	}
	if out.Snapshot != "" {
		if out.Spaces, err = a.S3.SnapshotSpaces(ctx, cfg, out.Snapshot); err != nil {
			out.SpacesErr = err.Error()
		}
	}
	var n int
	a.Store.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM files`).Scan(&n)
	out.Empty = n == 0
	a.render(w, r, "restore", "Restore", out)
}

// restore starts a restore in the background.
func (a *Admin) restore(w http.ResponseWriter, r *http.Request) {
	cfg, err := a.Store.GetS3Backup(r.Context())
	if err == nil && cfg == nil {
		err = errors.New("the cloud backup is not set up")
	}
	snap := r.FormValue("snapshot")
	if err == nil && !snapName.MatchString(snap) {
		err = errors.New("choose a snapshot")
	}
	to := "/admin/backups/restore?snapshot=" + url.QueryEscape(snap)
	if err != nil {
		back(w, r, to, err, "")
		return
	}
	var fn func(context.Context) (string, error)
	switch r.FormValue("what") {
	case "files":
		space, _ := strconv.ParseInt(r.FormValue("space"), 10, 64)
		folder := strings.Trim(strings.ReplaceAll(strings.TrimSpace(r.FormValue("folder")), "\\", "/"), "/")
		fn = func(ctx context.Context) (string, error) { return a.S3.RestoreFiles(ctx, cfg, snap, space, folder) }
	case "missing":
		fn = func(ctx context.Context) (string, error) { return a.S3.RestoreMissing(ctx, cfg, snap) }
	case "server":
		if r.FormValue("confirm") == "" {
			back(w, r, to, errors.New("tick the box to confirm that this server's database is to be replaced"), "")
			return
		}
		fn = func(ctx context.Context) (string, error) { return a.S3.RestoreServer(ctx, cfg, snap) }
	default:
		back(w, r, to, errors.New("unknown kind of restore"), "")
		return
	}
	err = a.S3.Start(fn)
	back(w, r, to, err, "Restore started.")
}
