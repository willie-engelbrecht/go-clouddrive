package apiclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestCertChanged checks that a server whose certificate is not the pinned
// one (for example after a reinstall) gives an UntrustedCertError with its
// new fingerprint, so the user can be asked to trust it, and that pinning
// that fingerprint then works.
func TestCertChanged(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	want := Fingerprint(srv.Certificate())

	for _, tc := range []struct {
		pin     string
		changed bool
	}{
		{"", false},                      // not trusted by the system
		{strings.Repeat("ab", 32), true}, // pinned an older certificate
	} {
		c, err := New(srv.URL, tc.pin)
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.Ping(context.Background())
		var u *UntrustedCertError
		if !errors.As(err, &u) || u.Fingerprint != want || u.Changed != tc.changed {
			t.Errorf("pin %q: got %v (%+v), want an untrusted certificate %s, changed %v", tc.pin, err, u, want, tc.changed)
		}
	}

	c, _ := New(srv.URL, want)
	if _, err := c.Ping(context.Background()); err != nil {
		t.Errorf("with the new pin: %v", err)
	}
}
