// Package s3test is a stand-in for S3 storage in tests.
package s3test

import (
	"bufio"
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Fake is a bucket that acts like Backblaze B2: it keeps every version of
// an object, and a delete without a version only hides the object.
type Fake struct {
	*httptest.Server
	Mu      sync.Mutex
	Objects map[string][]Version // oldest first
	next    int
	parts   map[string][]byte // of unfinished uploads, by upload id and number
	Puts    []string          // keys written
	Fail    func(string) bool // refuses to write a key, if set
	// Incident, if set, fails a write of a key as Backblaze B2 sometimes
	// does: 500 InternalError, "internal incident".
	Incident func(string) bool
}

// Version is one version of an object.
type Version struct {
	id     string
	Data   []byte
	Hidden bool // a delete marker
}

// New starts a Fake for the duration of the test. Its key ID is "goodkey";
// any secret is accepted.
func New(t testing.TB) *Fake {
	f := &Fake{Objects: map[string][]Version{}, parts: map[string][]byte{}}
	f.Server = httptest.NewServer(f)
	t.Cleanup(f.Close)
	return f
}

// Keys returns the visible keys with a prefix, sorted.
func (f *Fake) Keys(prefix string) []string {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	var out []string
	for k, vs := range f.Objects {
		if strings.HasPrefix(k, prefix) && !vs[len(vs)-1].Hidden {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// Get returns the current content of key, or nil.
func (f *Fake) Get(key string) []byte {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	vs := f.Objects[key]
	if len(vs) == 0 || vs[len(vs)-1].Hidden {
		return nil
	}
	return vs[len(vs)-1].Data
}

// Add stores a new version of key; call it with Mu held.
func (f *Fake) Add(key string, v Version) {
	f.next++
	v.id = "v" + strconv.Itoa(f.next)
	f.Objects[key] = append(f.Objects[key], v)
}

func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	q := r.URL.Query()
	body, _ := io.ReadAll(r.Body)
	if strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
		body = unchunk(body)
	}
	f.Mu.Lock()
	defer f.Mu.Unlock()
	fail := func(status int, code string) {
		w.WriteHeader(status)
		fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, code)
	}
	if !strings.Contains(r.Header.Get("Authorization"), "Credential=goodkey/") {
		fail(403, "InvalidAccessKeyId")
		return
	}
	switch {
	case r.Method == "GET" && q.Has("versions"):
		type ver struct {
			XMLName      xml.Name
			Key          string
			VersionId    string
			IsLatest     bool
			LastModified string
			Size         int
		}
		res := struct {
			XMLName  xml.Name `xml:"ListVersionsResult"`
			Versions []ver
		}{}
		var ks []string
		for k := range f.Objects {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		for _, k := range ks {
			vs := f.Objects[k]
			for i := len(vs) - 1; i >= 0 && strings.HasPrefix(k, q.Get("prefix")); i-- {
				name := "Version"
				if vs[i].Hidden {
					name = "DeleteMarker"
				}
				res.Versions = append(res.Versions, ver{xml.Name{Local: name}, k, vs[i].id, i == len(vs)-1, "2026-01-01T00:00:00.000Z", len(vs[i].Data)})
			}
		}
		xml.NewEncoder(w).Encode(res)
	case r.Method == "GET" && q.Has("uploads"):
		fmt.Fprint(w, "<ListMultipartUploadsResult></ListMultipartUploadsResult>")
	case r.Method == "GET" || r.Method == "HEAD":
		vs := f.Objects[key]
		if len(vs) == 0 || vs[len(vs)-1].Hidden {
			fail(404, "NoSuchKey")
			return
		}
		w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
		w.Header().Set("ETag", `"x"`)
		w.Header().Set("Content-Length", fmt.Sprint(len(vs[len(vs)-1].Data)))
		w.Write(vs[len(vs)-1].Data)
	case r.Method == "POST" && q.Has("uploads"):
		f.next++
		fmt.Fprintf(w, "<InitiateMultipartUploadResult><UploadId>u%d</UploadId></InitiateMultipartUploadResult>", f.next)
	case r.Method == "PUT" && q.Has("uploadId"):
		f.parts[q.Get("uploadId")+"/"+q.Get("partNumber")] = body
		w.Header().Set("ETag", `"x"`)
	case r.Method == "POST" && q.Has("uploadId"):
		var all []byte
		for i := 1; ; i++ {
			p, ok := f.parts[q.Get("uploadId")+"/"+strconv.Itoa(i)]
			if !ok {
				break
			}
			all = append(all, p...)
		}
		f.Add(key, Version{Data: all})
		fmt.Fprint(w, "<CompleteMultipartUploadResult><Bucket>b</Bucket><ETag>x</ETag></CompleteMultipartUploadResult>")
	case r.Method == "PUT":
		if f.Incident != nil && f.Incident(key) {
			w.WriteHeader(500)
			fmt.Fprint(w, "<Error><Code>InternalError</Code><Message>internal incident</Message></Error>")
			return
		}
		if f.Fail != nil && f.Fail(key) {
			fail(403, "AccessDenied")
			return
		}
		f.Add(key, Version{Data: body})
		f.Puts = append(f.Puts, key)
		w.Header().Set("ETag", `"x"`)
	case r.Method == "POST" && q.Has("delete"):
		var req struct {
			Object []struct{ Key, VersionId string }
		}
		xml.Unmarshal(body, &req)
		for _, o := range req.Object {
			if o.VersionId == "" {
				f.Add(o.Key, Version{Hidden: true})
				continue
			}
			var left []Version
			for _, v := range f.Objects[o.Key] {
				if v.id != o.VersionId {
					left = append(left, v)
				}
			}
			f.Objects[o.Key] = left
			if len(left) == 0 {
				delete(f.Objects, o.Key)
			}
		}
		fmt.Fprint(w, "<DeleteResult></DeleteResult>")
	default:
		fail(501, "NotImplemented")
	}
}

// unchunk decodes the aws-chunked encoding used over plain HTTP.
func unchunk(b []byte) []byte {
	br := bufio.NewReader(bytes.NewReader(b))
	var out []byte
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return out
		}
		size, _, _ := strings.Cut(strings.TrimSpace(line), ";")
		n, err := strconv.ParseInt(size, 16, 64)
		if err != nil || n == 0 {
			return out
		}
		chunk := make([]byte, n+2)
		io.ReadFull(br, chunk)
		out = append(out, chunk[:n]...)
	}
}
