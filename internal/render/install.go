package render

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// versionsURL lists the current Chrome for Testing builds. Tests replace it.
var versionsURL = "https://googlechromelabs.github.io/chrome-for-testing/last-known-good-versions-with-downloads.json"

// InstallDir is where Install puts browsers: the user's cache directory.
func InstallDir() (string, error) {
	c, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(c, "pauk", "browser"), nil
}

// Installed returns the newest browser Install has put on this machine.
func Installed() string {
	dir, err := InstallDir()
	if err != nil {
		return ""
	}
	name := "chrome-headless-shell"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	found, _ := filepath.Glob(filepath.Join(dir, "*", "*", name))
	if len(found) == 0 {
		return ""
	}
	sort.Strings(found)
	return found[len(found)-1]
}

func platform() (string, error) {
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "linux/amd64":
		return "linux64", nil
	case "darwin/arm64":
		return "mac-arm64", nil
	case "darwin/amd64":
		return "mac-x64", nil
	case "windows/amd64":
		return "win64", nil
	case "windows/386":
		return "win32", nil
	}
	return "", fmt.Errorf("no Chrome for Testing build for %s/%s; install Chromium yourself and pass --browser", runtime.GOOS, runtime.GOARCH)
}

// Install downloads the stable headless shell of Chrome for Testing into
// InstallDir and returns the path of its executable. It contacts Google's
// download servers and nothing else.
func Install(ctx context.Context, logf func(string, ...any)) (string, error) {
	plat, err := platform()
	if err != nil {
		return "", err
	}
	dir, err := InstallDir()
	if err != nil {
		return "", err
	}
	hc := &http.Client{Timeout: 30 * time.Minute}
	get := func(u string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != 200 {
			resp.Body.Close()
			return nil, fmt.Errorf("%s: %s", u, resp.Status)
		}
		return resp, nil
	}
	resp, err := get(versionsURL)
	if err != nil {
		return "", err
	}
	var list struct {
		Channels map[string]struct {
			Version   string
			Downloads map[string][]struct{ Platform, URL string }
		}
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&list)
	resp.Body.Close()
	if err != nil {
		return "", err
	}
	st := list.Channels["Stable"]
	var zipURL string
	for _, d := range st.Downloads["chrome-headless-shell"] {
		if d.Platform == plat {
			zipURL = d.URL
		}
	}
	if zipURL == "" || st.Version == "" || strings.ContainsAny(st.Version, `/\`) {
		return "", errors.New("the version list has no headless shell for " + plat)
	}
	// Chrome for Testing is published on Google's storage only; a list that
	// points anywhere else is not trusted.
	if zu, err := url.Parse(zipURL); err != nil || zu.Scheme != "https" || zu.Host != "storage.googleapis.com" {
		return "", fmt.Errorf("the version list points the download at %q, not at storage.googleapis.com", zipURL)
	}
	dest := filepath.Join(dir, st.Version)
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return "", err
	}
	logf("downloading Chrome headless shell %s (%s)", st.Version, plat)
	tmp, err := os.CreateTemp(dir, "download-*.zip")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	resp, err = get(zipURL)
	if err != nil {
		return "", err
	}
	n, err := io.Copy(tmp, io.LimitReader(resp.Body, 1<<30))
	resp.Body.Close()
	if err != nil {
		return "", err
	}
	zr, err := zip.NewReader(tmp, n)
	if err != nil {
		return "", err
	}
	root := filepath.Clean(dest) + string(os.PathSeparator)
	for _, f := range zr.File {
		p := filepath.Join(dest, f.Name)
		if !strings.HasPrefix(p, root) {
			return "", fmt.Errorf("archive entry %q escapes the install directory", f.Name)
		}
		if f.FileInfo().IsDir() {
			os.MkdirAll(p, 0o755)
			continue
		}
		if f.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return "", err
		}
		rc, err := f.Open()
		if err != nil {
			return "", err
		}
		out, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, f.Mode().Perm()|0o600)
		if err == nil {
			_, err = io.Copy(out, io.LimitReader(rc, 2<<30))
			if cerr := out.Close(); err == nil {
				err = cerr
			}
		}
		rc.Close()
		if err != nil {
			return "", err
		}
	}
	path := Installed()
	if path == "" {
		return "", errors.New("the archive did not contain the headless shell")
	}
	// A start that fails here is nearly always a missing system library.
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(cctx, path, "--version").CombinedOutput(); err != nil {
		return path, fmt.Errorf("installed, but it does not start: %v\n%s", err, strings.TrimSpace(string(out)))
	}
	return path, nil
}
