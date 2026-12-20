package server_test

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

// fakeS3 is a bucket that acts like Backblaze B2: it keeps every version of
// an object, and a delete without a version only hides the object.
type fakeS3 struct {
	*httptest.Server
	mu      sync.Mutex
	objects map[string][]fakeVersion // oldest first
	next    int
	parts   map[string][]byte // of unfinished uploads, by upload id and number
	puts    []string          // keys written
	fail    func(string) bool // refuses to write a key
}

type fakeVersion struct {
	id     string
	data   []byte
	hidden bool
}

func newFakeS3(t *testing.T) *fakeS3 {
	f := &fakeS3{objects: map[string][]fakeVersion{}, parts: map[string][]byte{}}
	f.Server = httptest.NewServer(f)
	t.Cleanup(f.Close)
	return f
}

// keys returns the visible keys with a prefix, sorted.
func (f *fakeS3) keys(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for k, vs := range f.objects {
		if strings.HasPrefix(k, prefix) && !vs[len(vs)-1].hidden {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func (f *fakeS3) get(key string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	vs := f.objects[key]
	if len(vs) == 0 || vs[len(vs)-1].hidden {
		return nil
	}
	return vs[len(vs)-1].data
}

func (f *fakeS3) add(key string, v fakeVersion) {
	f.next++
	v.id = "v" + strconv.Itoa(f.next)
	f.objects[key] = append(f.objects[key], v)
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	q := r.URL.Query()
	body, _ := io.ReadAll(r.Body)
	if strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
		body = unchunk(body)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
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
		for k := range f.objects {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		for _, k := range ks {
			vs := f.objects[k]
			for i := len(vs) - 1; i >= 0 && strings.HasPrefix(k, q.Get("prefix")); i-- {
				name := "Version"
				if vs[i].hidden {
					name = "DeleteMarker"
				}
				res.Versions = append(res.Versions, ver{xml.Name{Local: name}, k, vs[i].id, i == len(vs)-1, "2026-01-01T00:00:00.000Z", len(vs[i].data)})
			}
		}
		xml.NewEncoder(w).Encode(res)
	case r.Method == "GET" && q.Has("uploads"):
		fmt.Fprint(w, "<ListMultipartUploadsResult></ListMultipartUploadsResult>")
	case r.Method == "GET":
		vs := f.objects[key]
		if len(vs) == 0 || vs[len(vs)-1].hidden {
			fail(404, "NoSuchKey")
			return
		}
		w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
		w.Header().Set("ETag", `"x"`)
		w.Write(vs[len(vs)-1].data)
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
		f.add(key, fakeVersion{data: all})
		fmt.Fprint(w, "<CompleteMultipartUploadResult><Bucket>b</Bucket><ETag>x</ETag></CompleteMultipartUploadResult>")
	case r.Method == "PUT":
		if f.fail != nil && f.fail(key) {
			fail(403, "AccessDenied")
			return
		}
		f.add(key, fakeVersion{data: body})
		f.puts = append(f.puts, key)
		w.Header().Set("ETag", `"x"`)
	case r.Method == "POST" && q.Has("delete"):
		var req struct {
			Object []struct{ Key, VersionId string }
		}
		xml.Unmarshal(body, &req)
		for _, o := range req.Object {
			if o.VersionId == "" {
				f.add(o.Key, fakeVersion{hidden: true})
				continue
			}
			var left []fakeVersion
			for _, v := range f.objects[o.Key] {
				if v.id != o.VersionId {
					left = append(left, v)
				}
			}
			f.objects[o.Key] = left
			if len(left) == 0 {
				delete(f.objects, o.Key)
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
