package syncengine

import "testing"

func TestRules(t *testing.T) {
	r := parseRules("# comment\n*.log\n  build/ \n/out\ndocs/*.pdf\n[bad\n")
	r.skip = []string{"Shared/team"}
	for rel, want := range map[string]bool{
		"a.log":             true,
		"x/y/a.log":         true,
		"a.log.txt":         false,
		"build":             true,
		"src/build/x.o":     true,
		"out":               true,
		"out/a":             true,
		"src/out":           false,
		"docs/a.pdf":        true,
		"docs/sub/a.pdf":    false,
		"other/docs/a.pdf":  false,
		"Shared/team":       true,
		"Shared/team/a.txt": true,
		"Shared/teamwork":   false,
		"notes.txt":         false,
	} {
		if got := r.match(rel); got != want {
			t.Errorf("match(%q) = %v, want %v", rel, got, want)
		}
	}
}
