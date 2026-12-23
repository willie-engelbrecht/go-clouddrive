// Package apiclient talks to the Go-CloudDrive server.
package apiclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"go-clouddrive/internal/shared/proto"
	"go-clouddrive/internal/shared/version"
)

// Error is a non-2xx response from the server.
type Error struct {
	Status int
	Msg    string
}

func (e *Error) Error() string { return fmt.Sprintf("server: %d %s", e.Status, e.Msg) }

// StatusOf returns the HTTP status of an *Error, or 0.
func StatusOf(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

// IsTransient reports whether retrying the request later may succeed.
func IsTransient(err error) bool {
	if err == nil {
		return false
	}
	switch s := StatusOf(err); {
	case s == 0:
		return !errors.Is(err, context.Canceled)
	case s == http.StatusTooManyRequests, s == http.StatusRequestTimeout, s >= 500 && s != http.StatusInsufficientStorage:
		return true
	}
	return false
}

// UntrustedCertError is returned when the server's certificate is not
// trusted by the system and not pinned, or (Changed) is not the pinned one,
// for example after the server was reinstalled. Fingerprint is the hex
// SHA-256 of the leaf certificate, for the user to confirm.
type UntrustedCertError struct {
	Fingerprint string
	Changed     bool
	Err         error
}

var errPinMismatch = errors.New("server certificate does not match the pinned certificate")

func (e *UntrustedCertError) Error() string {
	return "the server's certificate is not trusted: " + e.Err.Error()
}

// Counter receives the number of bytes moved over the network.
type Counter interface {
	AddUp(n int64)
	AddDown(n int64)
}

type Client struct {
	base    string // e.g. https://host:8443
	pin     string
	session atomic.Value // string
	hc      *http.Client
	Counter Counter
	names   sync.Map // vault id -> *gcrypto.Names, see names.go
	// OnUntrusted, if set, is called on the request's goroutine when a
	// request fails with an UntrustedCertError.
	OnUntrusted func(*UntrustedCertError)

	upLimit, downLimit rateLimit
}

// New creates a client. pin, if set, is the hex SHA-256 of the server's
// certificate; it is then trusted even if self-signed (and only it).
func New(serverURL, pin string) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(serverURL), "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("invalid server URL %q (expected https://host:port)", serverURL)
	}
	c := &Client{base: u.String(), pin: strings.ToLower(pin)}
	c.session.Store("")
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if c.pin != "" {
		tlsCfg.InsecureSkipVerify = true // replaced by the pin check below
		tlsCfg.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || Fingerprint(cs.PeerCertificates[0]) != c.pin {
				return errPinMismatch
			}
			return nil
		}
	}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:       tlsCfg,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 2 * time.Minute,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		// HTTP/1.1 only: the WebSocket upgrade needs it, and parallel transfers
		// do better on separate connections than multiplexed on one.
		ForceAttemptHTTP2: false,
	}
	c.hc = &http.Client{Transport: tr}
	return c, nil
}

func Fingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:])
}

// FetchFingerprint connects to the server without verification and returns
// the fingerprint of its certificate.
func FetchFingerprint(serverURL string) (string, error) {
	u, err := url.Parse(serverURL)
	if err != nil {
		return "", err
	}
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "443")
	}
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp", host,
		&tls.Config{InsecureSkipVerify: true}) // only to read the certificate
	if err != nil {
		return "", err
	}
	defer conn.Close()
	certs := conn.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return "", errors.New("no certificate")
	}
	return Fingerprint(certs[0]), nil
}

func (c *Client) SetSession(s string) { c.session.Store(s) }
func (c *Client) Session() string     { return c.session.Load().(string) }
func (c *Client) BaseURL() string     { return c.base }

func (c *Client) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+proto.APIPrefix+path, body)
	if err != nil {
		return nil, err
	}
	if s := c.Session(); s != "" {
		req.Header.Set("Authorization", "Bearer "+s)
	}
	req.Header.Set("User-Agent", "Go-CloudDrive-client")
	req.Header.Set(proto.HeaderVersion, version.Version)
	return req, nil
}

func (c *Client) send(req *http.Request) (*http.Response, error) {
	resp, err := c.hc.Do(req)
	if err != nil {
		var uae x509.UnknownAuthorityError
		var hne x509.HostnameError
		var cie x509.CertificateInvalidError
		changed := errors.Is(err, errPinMismatch)
		if changed || errors.As(err, &uae) || errors.As(err, &hne) || errors.As(err, &cie) {
			fp, ferr := FetchFingerprint(c.base)
			if ferr == nil {
				u := &UntrustedCertError{Fingerprint: fp, Changed: changed, Err: err}
				if c.OnUntrusted != nil {
					c.OnUntrusted(u)
				}
				return nil, u
			}
		}
		return nil, err
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		var er proto.ErrorResponse
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if json.Unmarshal(b, &er) != nil || er.Error == "" {
			er.Error = strings.TrimSpace(string(b))
		}
		return nil, &Error{Status: resp.StatusCode, Msg: er.Error}
	}
	return resp, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := c.newRequest(ctx, method, path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.send(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// ClientUpdate asks which client installer the server offers for goos;
// nil when it offers none.
func (c *Client) ClientUpdate(ctx context.Context, goos string) (*proto.ClientUpdate, error) {
	req, err := c.newRequest(ctx, "GET", "/client-update?os="+url.QueryEscape(goos), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.send(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	var u proto.ClientUpdate
	return &u, json.NewDecoder(resp.Body).Decode(&u)
}

// DownloadInstaller opens a client installer from /downloads/. The caller
// must close it.
func (c *Client) DownloadInstaller(ctx context.Context, file string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", c.base+"/downloads/"+url.PathEscape(file), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Go-CloudDrive-client")
	resp, err := c.send(req)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// Ping measures the round trip time of a minimal request.
// Timing starts once a connection is ready, so connecting (TCP and TLS
// handshakes after a reconnect) does not count as latency.
func (c *Client) Ping(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { start = time.Now() }})
	err := c.doJSON(ctx, "GET", "/ping", nil, nil)
	return time.Since(start), err
}

func (c *Client) Login(ctx context.Context, req proto.LoginRequest) (*proto.LoginResponse, error) {
	var out proto.LoginResponse
	if err := c.doJSON(ctx, "POST", "/login", req, &out); err != nil {
		return nil, err
	}
	c.SetSession(out.Session)
	return &out, nil
}

// Pairing asks for a one-time code that signs a phone in as this user.
func (c *Client) Pairing(ctx context.Context) (*proto.Pairing, error) {
	var out proto.Pairing
	return &out, c.doJSON(ctx, "POST", "/pairing", nil, &out)
}

func (c *Client) Logout(ctx context.Context) error { return c.doJSON(ctx, "POST", "/logout", nil, nil) }

func (c *Client) Spaces(ctx context.Context) ([]proto.Space, error) {
	var out []proto.Space
	return out, c.doJSON(ctx, "GET", "/spaces", nil, &out)
}

func (c *Client) GetKeys(ctx context.Context) (*proto.Keys, error) {
	var out proto.Keys
	return &out, c.doJSON(ctx, "GET", "/keys", nil, &out)
}

func (c *Client) PutKeys(ctx context.Context, k *proto.Keys) error {
	return c.doJSON(ctx, "PUT", "/keys", k, nil)
}

// ChangeKeys replaces the passphrase-wrapped keys (see proto.KeyChange).
func (c *Client) ChangeKeys(ctx context.Context, k *proto.KeyChange) error {
	return c.doJSON(ctx, "POST", "/keys/change", k, nil)
}

// OldKeyFiles lists files of a space still encrypted with an older key.
func (c *Client) OldKeyFiles(ctx context.Context, space, after int64) ([]proto.FileEntry, error) {
	var out []proto.FileEntry
	err := c.doJSON(ctx, "GET", fmt.Sprintf("/spaces/%d/old-key-files?after=%d&limit=200", space, after), nil, &out)
	return c.decEntries(space, out), err
}

// UncheckedFiles lists files of a space uploaded before compression.
func (c *Client) UncheckedFiles(ctx context.Context, space, after int64) ([]proto.FileEntry, error) {
	var out []proto.FileEntry
	err := c.doJSON(ctx, "GET", fmt.Sprintf("/spaces/%d/unchecked-files?after=%d&limit=200", space, after), nil, &out)
	return c.decEntries(space, out), err
}

// Versions lists the kept earlier contents of a file, newest first.
func (c *Client) Versions(ctx context.Context, space int64, path string) ([]proto.FileVersion, error) {
	path, err := c.encPath(space, path)
	if err != nil {
		return nil, err
	}
	var out []proto.FileVersion
	err = c.doJSON(ctx, "GET", fmt.Sprintf("/spaces/%d/versions?%s", space, url.Values{"path": {path}}.Encode()), nil, &out)
	return c.decVersions(space, out, ""), err
}

// Trash lists deleted files that can be restored; q filters by path.
func (c *Client) Trash(ctx context.Context, space int64, q string) ([]proto.FileVersion, error) {
	v := url.Values{"q": {q}}
	if c.namesOf(space) != nil {
		v = url.Values{"limit": {"5000"}} // filtered by decVersions
	}
	var out []proto.FileVersion
	err := c.doJSON(ctx, "GET", fmt.Sprintf("/spaces/%d/trash?%s", space, v.Encode()), nil, &out)
	return c.decVersions(space, out, q), err
}

// DeleteForever removes a file in the trash and its earlier versions.
func (c *Client) DeleteForever(ctx context.Context, space, versionID int64) error {
	return c.doJSON(ctx, "DELETE", fmt.Sprintf("/spaces/%d/trash/%d", space, versionID), nil, nil)
}

// Restore makes a version the current content again (at its own path, or
// at to).
func (c *Client) Restore(ctx context.Context, space, versionID int64, to string) (*proto.FileEntry, error) {
	to, err := c.encPath(space, to)
	if err != nil {
		return nil, err
	}
	var out proto.FileEntry
	if err := c.doJSON(ctx, "POST", fmt.Sprintf("/spaces/%d/restore", space), proto.RestoreRequest{VersionID: versionID, Path: to}, &out); err != nil {
		return nil, err
	}
	return c.decEntry(space, &out)
}

func (c *Client) Changes(ctx context.Context, space, since int64) (*proto.ChangesResponse, error) {
	var out proto.ChangesResponse
	err := c.doJSON(ctx, "GET", fmt.Sprintf("/spaces/%d/changes?since=%d&limit=1000", space, since), nil, &out)
	out.Entries = c.decEntries(space, out.Entries)
	return &out, err
}

// UploadInfo describes an encrypted file to upload.
type UploadInfo struct {
	Path         string
	BaseVersion  int64
	PlainSize    int64
	CipherSize   int64
	MTime        int64 // unix ms
	ContentMAC   string
	CipherSHA256 string
	KeyVersion   int64  // space key version that encrypted it
	Reencrypt    bool   // same content under a new key: the server keeps no version of the old
	Compression  string // "zstd" or "none" (see proto.HeaderCompression)
}

// Upload sends encrypted content read from body.
// Upload sends encrypted content. A body larger than ResumableThreshold
// that is an io.ReaderAt (a file) goes in chunks that survive a dropped
// connection.
func (c *Client) Upload(ctx context.Context, space int64, info UploadInfo, body io.Reader) (*proto.FileEntry, error) {
	p, err := c.encPath(space, info.Path)
	if err != nil {
		return nil, err
	}
	info.Path = p
	e, err := c.upload(ctx, space, info, body)
	if err != nil {
		return nil, err
	}
	return c.decEntry(space, e)
}

func (c *Client) upload(ctx context.Context, space int64, info UploadInfo, body io.Reader) (*proto.FileEntry, error) {
	if ra, ok := body.(io.ReaderAt); ok && info.CipherSize > ResumableThreshold {
		e, err := c.uploadResumable(ctx, space, info, ra)
		if s := StatusOf(err); s != http.StatusNotFound && s != http.StatusMethodNotAllowed {
			return e, err
		}
		// A server without resumable uploads: send it whole.
		body = io.NewSectionReader(ra, 0, info.CipherSize)
	}
	req, err := c.uploadRequest(ctx, "PUT", fmt.Sprintf("/spaces/%d/files", space), info, &countReader{body, c.Counter, true, &c.upLimit})
	if err != nil {
		return nil, err
	}
	req.ContentLength = info.CipherSize
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := c.send(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out proto.FileEntry
	return &out, json.NewDecoder(resp.Body).Decode(&out)
}

// uploadRequest makes a request that declares an upload, by path, base
// version and headers.
func (c *Client) uploadRequest(ctx context.Context, method, path string, info UploadInfo, body io.Reader) (*http.Request, error) {
	q := url.Values{"path": {info.Path}, "base_version": {strconv.FormatInt(info.BaseVersion, 10)}}
	req, err := c.newRequest(ctx, method, path+"?"+q.Encode(), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set(proto.HeaderPlainSize, strconv.FormatInt(info.PlainSize, 10))
	req.Header.Set(proto.HeaderMTime, strconv.FormatInt(info.MTime, 10))
	req.Header.Set(proto.HeaderContentMAC, info.ContentMAC)
	req.Header.Set(proto.HeaderCipherSHA256, info.CipherSHA256)
	req.Header.Set(proto.HeaderKeyVersion, strconv.FormatInt(max(info.KeyVersion, 1), 10))
	if info.Reencrypt {
		req.Header.Set(proto.HeaderReencrypt, "1")
	}
	if info.Compression != "" {
		req.Header.Set(proto.HeaderCompression, info.Compression)
		req.Header.Set(proto.HeaderCipherSize, strconv.FormatInt(info.CipherSize, 10))
	}
	return req, nil
}

// Resumable uploads: content above ResumableThreshold goes in chunks of
// ChunkSize; after a failed chunk the client asks how much arrived and
// carries on from there.
var (
	ResumableThreshold int64 = 8 << 20
	ChunkSize          int64 = 4 << 20
	chunkRetries             = 8
)

func (c *Client) uploadResumable(ctx context.Context, space int64, info UploadInfo, body io.ReaderAt) (*proto.FileEntry, error) {
	base := fmt.Sprintf("/spaces/%d/uploads", space)
	req, err := c.uploadRequest(ctx, "POST", base, info, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.send(req)
	if err != nil {
		return nil, err
	}
	var st proto.UploadStatus
	err = json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if err != nil {
		return nil, err
	}
	sess := base + "/" + st.ID
	offset, failures := int64(0), 0
	for offset < info.CipherSize {
		n := min(ChunkSize, info.CipherSize-offset)
		err := c.uploadChunk(ctx, sess, offset, io.NewSectionReader(body, offset, n), n, &st)
		if err == nil {
			offset, failures = st.Received, 0
			continue
		}
		if !IsTransient(err) && StatusOf(err) != http.StatusRequestedRangeNotSatisfiable {
			return nil, err
		}
		if failures++; failures > chunkRetries {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(min(1<<failures, 30)) * time.Second / 2):
		}
		if err := c.doJSON(ctx, "GET", sess, nil, &st); err == nil {
			offset = st.Received
		}
	}
	var out proto.FileEntry
	return &out, c.doJSON(ctx, "POST", sess+"/commit", nil, &out)
}

func (c *Client) uploadChunk(ctx context.Context, sess string, offset int64, r io.Reader, n int64, st *proto.UploadStatus) error {
	req, err := c.newRequest(ctx, "PUT", sess+"?offset="+strconv.FormatInt(offset, 10), &countReader{r, c.Counter, true, &c.upLimit})
	if err != nil {
		return err
	}
	req.ContentLength = n
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := c.send(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(st)
}

// Download opens the encrypted content of a file version. The caller must
// close the returned body.
func (c *Client) Download(ctx context.Context, space, fileID, version int64) (io.ReadCloser, error) {
	req, err := c.newRequest(ctx, "GET", fmt.Sprintf("/spaces/%d/files/%d/content?version=%d", space, fileID, version), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.send(req)
	if err != nil {
		return nil, err
	}
	return &countReadCloser{countReader{resp.Body, c.Counter, false, &c.downLimit}, resp.Body}, nil
}

func (c *Client) Delete(ctx context.Context, space int64, path string, baseVersion int64) error {
	path, err := c.encPath(space, path)
	if err != nil {
		return err
	}
	q := url.Values{"path": {path}, "base_version": {strconv.FormatInt(baseVersion, 10)}}
	return c.doJSON(ctx, "DELETE", fmt.Sprintf("/spaces/%d/files?%s", space, q.Encode()), nil, nil)
}

func (c *Client) Mkdir(ctx context.Context, space int64, path string) error {
	path, err := c.encPath(space, path)
	if err != nil {
		return err
	}
	return c.doJSON(ctx, "POST", fmt.Sprintf("/spaces/%d/mkdir", space), proto.MkdirRequest{Path: path}, nil)
}

func (c *Client) Move(ctx context.Context, space int64, from, to string, baseVersion int64) (*proto.MoveResponse, error) {
	from, err := c.encPath(space, from)
	if err != nil {
		return nil, err
	}
	if to, err = c.encPath(space, to); err != nil {
		return nil, err
	}
	var out proto.MoveResponse
	err = c.doJSON(ctx, "POST", fmt.Sprintf("/spaces/%d/move", space), proto.MoveRequest{From: from, To: to, BaseVersion: baseVersion}, &out)
	out.Entries = c.decEntries(space, out.Entries)
	return &out, err
}

// Events connects the change notification WebSocket and delivers events
// until ctx ends or the connection drops (then the channel is closed).
func (c *Client) Events(ctx context.Context) (<-chan proto.Event, error) {
	u := strings.Replace(c.base, "http", "ws", 1) + proto.APIPrefix + "/ws"
	conn, _, err := websocket.Dial(ctx, u, &websocket.DialOptions{
		HTTPClient: c.hc,
		HTTPHeader: http.Header{"Authorization": {"Bearer " + c.Session()}, proto.HeaderVersion: {version.Version}},
	})
	if err != nil {
		return nil, err
	}
	ch := make(chan proto.Event, 16)
	go func() {
		defer close(ch)
		defer conn.CloseNow()
		for {
			_, msg, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var ev proto.Event
			if json.Unmarshal(msg, &ev) == nil {
				select {
				case ch <- ev:
				default:
				}
			}
		}
	}()
	return ch, nil
}

type countReader struct {
	r   io.Reader
	c   Counter
	up  bool
	lim *rateLimit
}

func (r *countReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p[:r.lim.chunk(len(p))])
	r.lim.wait(n)
	if r.c != nil && n > 0 {
		if r.up {
			r.c.AddUp(int64(n))
		} else {
			r.c.AddDown(int64(n))
		}
	}
	return n, err
}

type countReadCloser struct {
	countReader
	io.Closer
}
