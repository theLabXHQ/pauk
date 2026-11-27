package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

// tee writes to several sinks, standard output and the -o file, and keeps
// going when one of them fails: a reader that closes the pipe early
// (pauk ... -o all.txt | head) must not cut the file short. Standard output
// that goes away is dropped quietly; when nothing is left to write to,
// gone is called once, so that the crawl can stop. Any other failure (a
// full disk) is remembered and reported by Err.
type tee struct {
	mu    sync.Mutex
	sinks []io.Writer
	err   error
	gone  func()
	ended bool
}

func newTee(gone func(), sinks ...io.Writer) *tee {
	return &tee{sinks: sinks, gone: gone}
}

func (t *tee) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	live := t.sinks[:0]
	for _, w := range t.sinks {
		if _, err := w.Write(p); err != nil {
			if !(w == io.Writer(os.Stdout) && errors.Is(err, syscall.EPIPE)) && t.err == nil {
				t.err = fmt.Errorf("%s: %w", sinkName(w), err)
			}
			continue
		}
		live = append(live, w)
	}
	t.sinks = live
	if len(live) == 0 {
		if !t.ended && t.gone != nil {
			t.ended = true
			go t.gone()
		}
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

// Err returns the first failure other than standard output going away.
func (t *tee) Err() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}

func sinkName(w io.Writer) string {
	if f, ok := w.(*os.File); ok {
		return f.Name()
	}
	return "output"
}

// freeName returns name if no file has it, else the first of name.2.ext,
// name.3.ext ... that is free.
func freeName(name string) string {
	if _, err := os.Stat(name); os.IsNotExist(err) {
		return name
	}
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for i := 2; ; i++ {
		n := base + "." + strconv.Itoa(i) + ext
		if _, err := os.Stat(n); os.IsNotExist(err) {
			return n
		}
	}
}
