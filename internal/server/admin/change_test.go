package admin

import "testing"

func TestChange(t *testing.T) {
	n := func(v int64) *int64 { return &v }
	for _, tc := range []struct {
		d     *int64
		bytes bool
		want  string
	}{
		{nil, false, ""},
		{n(0), false, "no change in the last hour"},
		{n(12), false, "+12 in the last hour"},
		{n(-3), false, "−3 in the last hour"},
		{n(2048), true, "+2.00 KB in the last hour"},
	} {
		if got := change(tc.d, tc.bytes, "last hour"); got != tc.want {
			t.Errorf("change(%v, %v) = %q, want %q", tc.d, tc.bytes, got, tc.want)
		}
	}
}
