package main

import (
	"io"
	"os"
	"strings"
	"testing"

	"github.com/theLabXHQ/pauk/internal/output"
)

func TestBuildFilter(t *testing.T) {
	if f, err := buildFilter("", "", "", "", "", ""); err != nil || f != nil {
		t.Fatalf("no flags must give no filter: %v %v", f != nil, err)
	}
	if _, err := buildFilter("", "", "(", "", "", ""); err == nil {
		t.Error("a bad regular expression was accepted")
	}
	f, err := buildFilter("200,403", "", `/api/`, `internal`, "", "png, .CSS")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		url    string
		status int
		want   bool
	}{
		{"https://x/api/users", 200, true},
		{"https://x/api/users", 404, false},      // status not matched
		{"https://x/site/users", 200, false},     // regex not matched
		{"https://x/api/internal/x", 403, false}, // filtered by regex
		{"https://x/api/logo.png?v=2", 200, false},
		{"https://x/api/site.CSS", 200, false},
		{"https://x/api/data.json", 403, true},
	} {
		if got := f(&output.Record{URL: tc.url, Status: tc.status}); got != tc.want {
			t.Errorf("%s (%d): kept=%v, want %v", tc.url, tc.status, got, tc.want)
		}
	}
	// A status filter does not drop records that were never requested.
	f, _ = buildFilter("", "404", "", "", "", "")
	if !f(&output.Record{URL: "https://x/a", Status: 0}) || f(&output.Record{URL: "https://x/a", Status: 404}) {
		t.Error("--filter-status mishandles records without a status")
	}
}

// The short help names only flags that exist: every name in it appears in
// the full list printed by -hh.
func TestShortHelpFlagsExist(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	code := dispatch([]string{"-hh"})
	os.Stdout = old
	w.Close()
	out, _ := io.ReadAll(r)
	if code != 0 {
		t.Fatalf("-hh exited %d", code)
	}
	all := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.Fields(line); len(f) > 0 && strings.HasPrefix(f[0], "-") {
			all[strings.TrimPrefix(f[0], "-")] = true
		}
	}
	if len(all) < 50 {
		t.Fatalf("only %d flags in -hh", len(all))
	}
	for _, s := range shortHelp {
		for _, row := range s.rows {
			for _, n := range row.names {
				if !all[n] {
					t.Errorf("short help names -%s, which is not a flag", n)
				}
			}
		}
	}
}
