package render

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// chrome-headless-shell is preferred over a full browser wherever each is
// found: here a full Chromium on PATH and a headless shell in a Playwright
// cache.
func TestFindBrowserPrefersHeadlessShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts stand in for the browsers")
	}
	home, bin := t.TempDir(), t.TempDir()
	fake := func(path string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\necho Chromium 143\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	fake(filepath.Join(bin, "chromium"))
	shell := filepath.Join(home, ".cache/ms-playwright/chromium_headless_shell-1248/chrome-linux64/chrome-headless-shell")
	fake(shell)
	fake(filepath.Join(home, ".cache/ms-playwright/chromium-1248/chrome-linux64/chrome"))
	t.Setenv("PAUK_BROWSER", "")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local/share"))
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	got, err := FindBrowser()
	if err != nil || got != shell {
		t.Errorf("FindBrowser() = %q, %v; want the headless shell %q", got, err, shell)
	}
	os.Remove(shell)
	if got, _ := FindBrowser(); got != filepath.Join(bin, "chromium") {
		t.Errorf("without a headless shell: %q, want the chromium on PATH", got)
	}
}
