// Package admin serves the administrative web UI.
package admin

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go-clouddrive/internal/server/backup"
	"go-clouddrive/internal/server/db"
	"go-clouddrive/internal/server/metrics"
	"go-clouddrive/internal/server/storage"
	"go-clouddrive/internal/shared/version"
	"go-clouddrive/web"
)

const (
	cookieName = "gocd_admin"
	sessionTTL = 12 * time.Hour
)

type Admin struct {
	Store     *db.Store
	Metrics   *metrics.Metrics
	SecureTLS bool // set the Secure flag on cookies
	Install   Install
	Backups   *backup.Backups // nil when backups are off
	pages     map[string]*template.Template
	login     *template.Template
}

// Page is the data passed to every admin template.
type Page struct {
	Title, Nav      string
	Admin, CSRF     string
	Flash, FlashErr string
	TokenFor        int64 // set after creating a user: the flash links to the Tokens page
	Data            any
}

var funcs = template.FuncMap{
	"assetVersion": func() string { return assetVersion },
	"version":      func() string { return version.Version },
	"bytes":        HumanBytes,
	"date":         func(t time.Time) string { return t.Local().Format("2006-01-02") },
	"datetime":     func(t time.Time) string { return t.Local().Format("2006-01-02 15:04:05") },
	"ago":          ago,
	"online":       func(t sql.NullTime) bool { return t.Valid && time.Since(t.Time) < 2*time.Minute },
	"pct": func(a, b int64) float64 {
		if b <= 0 {
			return 0
		}
		return math.Min(100, math.Round(float64(a)*1000/float64(b))/10)
	},
	"gb": func(b int64) string { return strconv.FormatFloat(float64(b)/(1<<30), 'f', -1, 64) },
	"speed": func(b, ms int64) string {
		if ms <= 0 {
			return "–"
		}
		return HumanBytes(b*1000/ms) + "/s"
	},
}

// assetVersion is a hash of the static files. Pages add it to CSS and JS URLs
// so browsers fetch new files after an upgrade despite caching them.
var assetVersion = func() string {
	h := sha256.New()
	fs.WalkDir(web.FS, "static", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := fs.ReadFile(web.FS, p)
			h.Write([]byte(p))
			h.Write(b)
		}
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))[:12]
}()

func New(store *db.Store, m *metrics.Metrics, secure bool, inst Install) (*Admin, error) {
	a := &Admin{Store: store, Metrics: m, SecureTLS: secure, Install: inst, pages: map[string]*template.Template{}}
	for _, name := range []string{"dashboard", "users", "tokens", "devices", "volumes", "transfers", "install"} {
		t, err := template.New("").Funcs(funcs).ParseFS(web.FS, "templates/layout.html", "templates/"+name+".html")
		if err != nil {
			return nil, err
		}
		a.pages[name] = t
	}
	var err error
	a.login, err = template.New("").Funcs(funcs).ParseFS(web.FS, "templates/login.html")
	return a, err
}

func (a *Admin) Register(mux *http.ServeMux) {
	static, _ := fs.Sub(web.FS, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", cacheFor(http.FileServerFS(static))))
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, web.FS, "static/favicon.ico")
	})
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/admin/", http.StatusFound) })
	mux.HandleFunc("GET /admin/login", a.loginPage)
	mux.HandleFunc("POST /admin/login", a.loginPost)
	mux.HandleFunc("POST /admin/logout", a.auth(a.logout))

	mux.HandleFunc("GET /admin/{$}", a.auth(a.dashboard))
	mux.HandleFunc("GET /admin/api/stream", a.auth(a.metricsStream))
	mux.HandleFunc("GET /admin/users", a.auth(a.users))
	mux.HandleFunc("POST /admin/users", a.auth(a.createUser))
	mux.HandleFunc("POST /admin/users/{id}", a.auth(a.updateUser))
	mux.HandleFunc("POST /admin/users/{id}/delete", a.auth(a.deleteUser))
	mux.HandleFunc("POST /admin/users/{id}/reset-keys", a.auth(a.resetKeys))
	mux.HandleFunc("POST /admin/users/{id}/key-change", a.auth(a.requestKeyChange))
	mux.HandleFunc("GET /admin/tokens", a.auth(a.tokens))
	mux.HandleFunc("POST /admin/tokens", a.auth(a.createToken))
	mux.HandleFunc("POST /admin/tokens/{id}/revoke", a.auth(a.revokeToken))
	mux.HandleFunc("GET /admin/devices", a.auth(a.devices))
	mux.HandleFunc("POST /admin/devices/{id}/revoke", a.auth(a.revokeDevice))
	mux.HandleFunc("GET /admin/volumes", a.auth(a.volumes))
	mux.HandleFunc("POST /admin/volumes", a.auth(a.createVolume))
	mux.HandleFunc("POST /admin/backups", a.auth(a.backupNow))
	mux.HandleFunc("GET /admin/backups/{name}", a.auth(a.downloadBackup))
	mux.HandleFunc("POST /admin/volumes/{id}", a.auth(a.updateVolume))
	mux.HandleFunc("POST /admin/volumes/{id}/delete", a.auth(a.deleteVolume))
	mux.HandleFunc("GET /admin/transfers", a.auth(a.transfers))
	mux.HandleFunc("GET /admin/install", a.auth(a.installPage))
	a.Install.Register(mux)
}

func cacheFor(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=3600")
		h.ServeHTTP(w, r)
	})
}

// ---- auth ----

type ctxKey struct{}

type adminCtx struct {
	user    *db.User
	session *db.Session
}

func current(r *http.Request) *adminCtx { return r.Context().Value(ctxKey{}).(*adminCtx) }

// auth requires an admin session; POST requests must carry the CSRF token.
func (a *Admin) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w)
		c, err := r.Cookie(cookieName)
		var s *db.Session
		var u *db.User
		if err == nil {
			s, err = a.Store.LookupSession(r.Context(), c.Value)
		}
		if err == nil && s.DeviceID == 0 {
			u, err = a.Store.GetUser(r.Context(), s.UserID)
		}
		if err != nil || s.DeviceID != 0 || u.Role != "admin" {
			if strings.HasPrefix(r.URL.Path, "/admin/api/") {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, "/admin/login", http.StatusFound)
			return
		}
		if r.Method == http.MethodPost && subtle.ConstantTimeCompare([]byte(r.FormValue("csrf")), []byte(s.CSRF)) != 1 {
			http.Error(w, "invalid form token, reload the page and try again", http.StatusForbidden)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, &adminCtx{user: u, session: s})))
	}
}

func setSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self'; img-src 'self' data:")
}

func (a *Admin) loginPage(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w)
	a.login.ExecuteTemplate(w, "login", Page{FlashErr: r.URL.Query().Get("err")})
}

func (a *Admin) loginPost(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w)
	u, err := a.Store.CheckPassword(r.Context(), strings.TrimSpace(r.FormValue("username")), r.FormValue("password"))
	if err != nil {
		time.Sleep(500 * time.Millisecond)
		http.Redirect(w, r, "/admin/login?err="+url.QueryEscape("Wrong username or password."), http.StatusFound)
		return
	}
	tok, _, err := a.Store.CreateSession(r.Context(), u.ID, 0, sessionTTL)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: tok, Path: "/", HttpOnly: true, Secure: a.SecureTLS,
		SameSite: http.SameSiteStrictMode, MaxAge: int(sessionTTL.Seconds())})
	slog.Info("admin login", "user", u.Username)
	http.Redirect(w, r, "/admin/", http.StatusFound)
}

func (a *Admin) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		a.Store.DeleteSession(r.Context(), c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/admin/login", http.StatusFound)
}

// ---- rendering helpers ----

func (a *Admin) render(w http.ResponseWriter, r *http.Request, name, title string, data any) {
	ac := current(r)
	p := Page{Title: title, Nav: name, Admin: ac.user.Username, CSRF: ac.session.CSRF, Data: data,
		Flash: r.URL.Query().Get("ok"), FlashErr: r.URL.Query().Get("err")}
	p.TokenFor, _ = strconv.ParseInt(r.URL.Query().Get("new_user"), 10, 64)
	if name == "dashboard" {
		p.Nav = "dash"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := a.pages[name].ExecuteTemplate(w, "layout", p); err != nil {
		slog.Error("render", "page", name, "err", err)
	}
}

func back(w http.ResponseWriter, r *http.Request, to string, err error, ok string) {
	q := "ok=" + url.QueryEscape(ok)
	if err != nil {
		q = "err=" + url.QueryEscape(err.Error())
	}
	sep := "?"
	if strings.Contains(to, "?") {
		sep = "&"
	}
	http.Redirect(w, r, to+sep+q, http.StatusSeeOther)
}

func idParam(r *http.Request) int64 {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id
}

func gbParam(r *http.Request, name string) (int64, error) {
	v := strings.TrimSpace(r.FormValue(name))
	if v == "" {
		return 0, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f < 0 {
		return 0, fmt.Errorf("invalid size %q", v)
	}
	return int64(f * (1 << 30)), nil
}

func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	v := float64(n) / float64(div)
	if v < 10 {
		return fmt.Sprintf("%.2f %cB", v, "KMGTPE"[exp])
	}
	return fmt.Sprintf("%.1f %cB", v, "KMGTPE"[exp])
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	default:
		return t.Local().Format("2006-01-02")
	}
}

// ---- pages ----

// dashboard shows the whole server, or one device with ?device=id.
func (a *Admin) dashboard(w http.ResponseWriter, r *http.Request) {
	devs, err := a.Store.ListDevices(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var dev *db.Device
	id, _ := strconv.ParseInt(r.URL.Query().Get("device"), 10, 64)
	for i := range devs {
		if devs[i].ID == id {
			dev = &devs[i]
		}
	}
	if dev == nil {
		id = 0
	}
	t, err := a.totals(r.Context(), id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	a.render(w, r, "dashboard", "Dashboard", map[string]any{"Totals": t, "Devices": devs, "Device": dev})
}

// totals returns the dashboard tiles of a device, or of the whole server
// when dev is 0, including traffic not flushed to the database yet.
func (a *Admin) totals(ctx context.Context, dev int64) (*db.Totals, error) {
	var t *db.Totals
	var err error
	if dev == 0 {
		t, err = a.Store.Totals(ctx)
	} else {
		t, err = a.Store.DeviceTotals(ctx, dev)
	}
	if err != nil {
		return nil, err
	}
	live := a.Metrics.Live(dev)
	t.BytesIn += live.BytesIn
	t.BytesOut += live.BytesOut
	t.Uploads += live.Uploads
	t.Downloads += live.Downloads
	return t, nil
}

// live returns the live counters with the latency to show.
func (a *Admin) live(ctx context.Context, dev int64) metrics.Live {
	l := a.Metrics.Live(dev)
	if dev != 0 {
		l.LatencyMS = a.Store.DeviceLatency(ctx, dev) // nil when offline
	} else if l.LatencyMS == nil {
		l.LatencyMS = a.Store.AvgDeviceLatency(ctx)
	}
	return l
}

type series struct {
	TS            []int64    `json:"ts"`
	InRate        []float64  `json:"in_rate"`
	OutRate       []float64  `json:"out_rate"`
	Uploads       []float64  `json:"uploads"`
	Downloads     []float64  `json:"downloads"`
	Latency       []*float64 `json:"latency"`
	Files         []*int64   `json:"files"`
	BucketSeconds int        `json:"bucket_seconds"`
}

// series returns the chart data for a time range, bucketed so a chart never
// has more than a few hundred points.
func (a *Admin) series(ctx context.Context, rangeKey string, dev int64) (*series, error) {
	ranges := map[string]struct{ span, bucket time.Duration }{
		"15m": {15 * time.Minute, metrics.Interval},
		"1h":  {time.Hour, metrics.Interval},
		"24h": {24 * time.Hour, 5 * time.Minute},
		"7d":  {7 * 24 * time.Hour, time.Hour},
		"30d": {30 * 24 * time.Hour, 4 * time.Hour},
	}
	rg, ok := ranges[rangeKey]
	if !ok {
		rg = ranges["1h"]
	}
	end := time.Now().Truncate(rg.bucket).Add(rg.bucket)
	start := end.Add(-rg.span)
	var rows []db.MinuteMetrics
	var err error
	if dev == 0 {
		rows, err = a.Store.MetricsSince(ctx, start)
	} else {
		rows, err = a.Store.DeviceMetricsSince(ctx, dev, start)
	}
	if err != nil {
		return nil, err
	}
	n := int(rg.span / rg.bucket)
	type bucket struct {
		in, out, up, down int64
		latSum            float64
		latN              int
		files             *int64
	}
	bs := make([]bucket, n)
	for _, m := range rows {
		i := int(m.TS.Sub(start) / rg.bucket)
		if i < 0 || i >= n {
			continue
		}
		b := &bs[i]
		b.in += m.BytesIn
		b.out += m.BytesOut
		b.up += m.Uploads
		b.down += m.Downloads
		if m.AvgLatencyMS != nil {
			b.latSum += *m.AvgLatencyMS
			b.latN++
		}
		f := m.FilesTotal
		b.files = &f
	}
	secs := rg.bucket.Seconds()
	mins := rg.bucket.Minutes()
	out := &series{BucketSeconds: int(secs)}
	for i, b := range bs {
		out.TS = append(out.TS, start.Add(time.Duration(i)*rg.bucket).UnixMilli())
		out.InRate = append(out.InRate, float64(b.in)/secs)
		out.OutRate = append(out.OutRate, float64(b.out)/secs)
		out.Uploads = append(out.Uploads, float64(b.up)/mins)
		out.Downloads = append(out.Downloads, float64(b.down)/mins)
		var lat *float64
		if b.latN > 0 {
			v := b.latSum / float64(b.latN)
			lat = &v
		}
		out.Latency = append(out.Latency, lat)
		out.Files = append(out.Files, b.files)
	}
	return out, nil
}

// metricsStream sends the dashboard data as server-sent events every 2 s:
// tiles and live counters each time, the chart series at the start and
// after each metrics.Interval was stored. A stream ends after 5
// minutes; the browser reconnects, which checks the admin session again.
func (a *Admin) metricsStream(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rangeKey := r.URL.Query().Get("range")
	dev, _ := strconv.ParseInt(r.URL.Query().Get("device"), 10, 64)
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no") // no buffering in reverse proxies

	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	stop := time.After(5 * time.Minute)
	var sent time.Time // stored interval the last series included
	for {
		ev := struct {
			Totals *db.Totals   `json:"totals"`
			Live   metrics.Live `json:"live"`
			Series *series      `json:"series,omitempty"`
		}{Live: a.live(ctx, dev)}
		var err error
		if ev.Totals, err = a.totals(ctx, dev); err != nil {
			return
		}
		// An interval's row is written just after it ends; allow 3 s.
		if m := time.Now().Add(-3 * time.Second).Truncate(metrics.Interval); m != sent {
			if ev.Series, err = a.series(ctx, rangeKey, dev); err != nil {
				return
			}
			sent = m
		}
		b, _ := json.Marshal(ev)
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil || rc.Flush() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-tick.C:
		}
	}
}

func (a *Admin) users(w http.ResponseWriter, r *http.Request) {
	us, err := a.Store.ListUsers(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	a.render(w, r, "users", "Users", us)
}

func validRole(r string) bool { return r == "user" || r == "admin" }

func (a *Admin) createUser(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("username"))
	role := r.FormValue("role")
	quota, err := gbParam(r, "quota_gb")
	if err == nil && (len(name) < 2 || len(name) > 64 || strings.ContainsAny(name, " /\\:")) {
		err = errors.New("username must be 2-64 characters without spaces or slashes")
	}
	if err == nil && !validRole(role) {
		err = errors.New("invalid role")
	}
	if err == nil && role == "admin" && len(r.FormValue("password")) < 8 {
		err = errors.New("admins need a password of at least 8 characters")
	}
	if err != nil {
		back(w, r, "/admin/users", err, "")
		return
	}
	u, err := a.Store.CreateUser(r.Context(), name, role, quota)
	if errors.Is(err, db.ErrExists) {
		err = fmt.Errorf("user %q already exists", name)
	}
	if err == nil && r.FormValue("password") != "" {
		err = a.Store.SetPassword(r.Context(), u.ID, r.FormValue("password"))
	}
	if err != nil {
		back(w, r, "/admin/users", err, "")
		return
	}
	back(w, r, fmt.Sprintf("/admin/users?new_user=%d", u.ID), nil, fmt.Sprintf("User %s created.", name))
}

func (a *Admin) updateUser(w http.ResponseWriter, r *http.Request) {
	id := idParam(r)
	quota, err := gbParam(r, "quota_gb")
	role := r.FormValue("role")
	if err == nil && !validRole(role) {
		err = errors.New("invalid role")
	}
	disabled := r.FormValue("disabled") != ""
	if err == nil && id == current(r).user.ID && (disabled || role != "admin") {
		err = errors.New("you cannot disable or demote yourself")
	}
	if err == nil {
		err = a.Store.UpdateUser(r.Context(), id, role, disabled, r.FormValue("read_only") != "", quota)
	}
	back(w, r, "/admin/users", err, "User updated.")
}

func (a *Admin) deleteUser(w http.ResponseWriter, r *http.Request) {
	id := idParam(r)
	var err error
	if id == current(r).user.ID {
		err = errors.New("you cannot delete yourself")
	} else {
		err = a.Store.DeleteUser(r.Context(), id)
	}
	back(w, r, "/admin/users", err, "User deleted.")
}

func (a *Admin) resetKeys(w http.ResponseWriter, r *http.Request) {
	err := a.Store.ResetKeys(r.Context(), idParam(r))
	back(w, r, "/admin/users", err, "Encryption reset. The user's devices must sign in again and choose a new passphrase.")
}

func (a *Admin) requestKeyChange(w http.ResponseWriter, r *http.Request) {
	mode := r.FormValue("mode")
	err := a.Store.RequestKeyChange(r.Context(), idParam(r), mode)
	msg := "Request cancelled."
	if mode != "" {
		msg = "Requested. The user's next signed-in device asks them for a new passphrase."
	}
	back(w, r, "/admin/users", err, msg)
}

func (a *Admin) tokens(w http.ResponseWriter, r *http.Request) {
	a.renderTokens(w, r, "", "")
}

func (a *Admin) renderTokens(w http.ResponseWriter, r *http.Request, newToken, newUser string) {
	us, err := a.Store.ListUsers(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	ts, err := a.Store.ListTokens(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	sel, _ := strconv.ParseInt(r.FormValue("user"), 10, 64)
	if sel == 0 {
		sel, _ = strconv.ParseInt(r.FormValue("user_id"), 10, 64)
	}
	a.render(w, r, "tokens", "Tokens", map[string]any{
		"Users": us, "Tokens": ts, "SelectedUser": sel, "NewToken": newToken, "NewTokenUser": newUser,
	})
}

func (a *Admin) createToken(w http.ResponseWriter, r *http.Request) {
	uid, _ := strconv.ParseInt(r.FormValue("user_id"), 10, 64)
	name := strings.TrimSpace(r.FormValue("name"))
	u, err := a.Store.GetUser(r.Context(), uid)
	if err == nil && (name == "" || len(name) > 100) {
		err = errors.New("token name is required (max 100 characters)")
	}
	var tok string
	if err == nil {
		tok, err = a.Store.CreateToken(r.Context(), uid, name)
	}
	if err != nil {
		back(w, r, "/admin/tokens", err, "")
		return
	}
	// Render directly (no redirect) so the secret never appears in a URL.
	w.Header().Set("Cache-Control", "no-store")
	a.renderTokens(w, r, tok, u.Username)
}

func (a *Admin) revokeToken(w http.ResponseWriter, r *http.Request) {
	back(w, r, "/admin/tokens", a.Store.RevokeToken(r.Context(), idParam(r)), "Token revoked.")
}

func (a *Admin) devices(w http.ResponseWriter, r *http.Request) {
	ds, err := a.Store.ListDevices(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	a.render(w, r, "devices", "Devices", ds)
}

func (a *Admin) revokeDevice(w http.ResponseWriter, r *http.Request) {
	back(w, r, "/admin/devices", a.Store.RevokeDevice(r.Context(), idParam(r)), "Device signed out.")
}

type volumeView struct {
	db.Volume
	Free    int64
	Problem string
}

func (a *Admin) volumes(w http.ResponseWriter, r *http.Request) {
	vs, err := a.Store.ListVolumes(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := volumesPage{Volumes: make([]volumeView, len(vs))}
	for i, v := range vs {
		out.Volumes[i] = volumeView{Volume: v, Free: storage.VolumeFree(v)}
		if err := storage.CheckVolume(v.Path); err != nil {
			out.Volumes[i].Problem = err.Error()
		}
	}
	if a.Backups != nil {
		out.BackupDir, out.BackupKeep = a.Backups.Dir, a.Backups.Keep
		if out.Backups, err = a.Backups.List(); err != nil {
			out.BackupErr = err.Error()
		}
	}
	a.render(w, r, "volumes", "Volumes", out)
}

type volumesPage struct {
	Volumes    []volumeView
	Backups    []backup.Info
	BackupDir  string // "" when backups are off
	BackupKeep int
	BackupErr  string
}

func (a *Admin) backupNow(w http.ResponseWriter, r *http.Request) {
	if a.Backups == nil {
		back(w, r, "/admin/volumes", errors.New("backups are turned off (BACKUP_DIR is empty)"), "")
		return
	}
	info, err := a.Backups.Now(r.Context())
	back(w, r, "/admin/volumes", err, "Backup written: "+info.Name)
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

func (a *Admin) createVolume(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	p := strings.TrimSpace(r.FormValue("path"))
	capacity, err := gbParam(r, "capacity_gb")
	if err == nil && (name == "" || !filepath.IsAbs(p)) {
		err = errors.New("name and an absolute path are required")
	}
	if err == nil {
		err = storage.PrepareVolume(p)
	}
	if err == nil {
		err = a.Store.CreateVolume(r.Context(), name, p, capacity)
		if errors.Is(err, db.ErrExists) {
			err = fmt.Errorf("a volume named %q already exists", name)
		}
	}
	back(w, r, "/admin/volumes", err, "Volume added.")
}

func (a *Admin) updateVolume(w http.ResponseWriter, r *http.Request) {
	capacity, err := gbParam(r, "capacity_gb")
	status := r.FormValue("status")
	if err == nil && status != "active" && status != "readonly" && status != "disabled" {
		err = errors.New("invalid status")
	}
	if err == nil {
		err = a.Store.UpdateVolume(r.Context(), idParam(r), status, capacity)
	}
	back(w, r, "/admin/volumes", err, "Volume updated.")
}

func (a *Admin) deleteVolume(w http.ResponseWriter, r *http.Request) {
	err := a.Store.DeleteVolume(r.Context(), idParam(r))
	if errors.Is(err, db.ErrConflict) {
		err = errors.New("the volume still holds data")
	}
	back(w, r, "/admin/volumes", err, "Volume removed.")
}

func (a *Admin) transfers(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	ts, err := a.Store.ListTransfers(r.Context(), 500, q)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	a.render(w, r, "transfers", "Transfers", map[string]any{"Transfers": ts, "Q": q})
}
