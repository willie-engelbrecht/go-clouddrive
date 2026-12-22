package ui

import (
	"net/url"
	"testing"
)

func TestPairURL(t *testing.T) {
	s := pairURL("https://cloud.example.com:8443", "willie b", "gcp_abc+/", "ab12")
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "gocd" || u.Host != "pair" {
		t.Fatalf("%s: %v", s, err)
	}
	q := u.Query()
	if q.Get("s") != "https://cloud.example.com:8443" || q.Get("u") != "willie b" || q.Get("c") != "gcp_abc+/" || q.Get("fp") != "ab12" {
		t.Fatalf("query: %v", q)
	}
	if _, err := qrImage(s); err != nil {
		t.Fatal(err)
	}
	if q := pairURL("https://x", "u", "c", ""); q != "gocd://pair?c=c&s=https%3A%2F%2Fx&u=u" {
		t.Fatalf("no fingerprint: %s", q)
	}
}
