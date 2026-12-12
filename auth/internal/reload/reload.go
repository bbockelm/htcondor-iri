// Package reload holds a file's parsed contents and parses it again when
// the file changes on disk.
package reload

import (
	"fmt"
	"os"
	"sync"
	"time"
)

// File is a parsed file, reparsed when its modification time or size
// changes. It is safe for concurrent use.
type File[T any] struct {
	path  string
	parse func(path string) (T, error)

	mu     sync.Mutex
	val    T
	mod    time.Time
	size   int64
	loaded bool
}

// New parses path now and returns the File; a parse error is returned
// rather than deferred, so misconfiguration is caught at startup.
func New[T any](path string, parse func(path string) (T, error)) (*File[T], error) {
	f := &File[T]{path: path, parse: parse}
	if _, err := f.Get(); err != nil {
		return nil, err
	}
	return f, nil
}

// Get returns the current contents. If the file has changed and no longer
// parses, or has gone away, Get returns the error: callers refuse rather
// than keep using a table the administrator has replaced.
func (f *File[T]) Get() (T, error) {
	var zero T
	st, err := os.Stat(f.path)
	if err != nil {
		return zero, fmt.Errorf("%s: %w", f.path, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.loaded && st.ModTime().Equal(f.mod) && st.Size() == f.size {
		return f.val, nil
	}
	v, err := f.parse(f.path)
	if err != nil {
		f.loaded = false
		return zero, err
	}
	f.val, f.mod, f.size, f.loaded = v, st.ModTime(), st.Size(), true
	return v, nil
}

// Path returns the file's path.
func (f *File[T]) Path() string { return f.path }
