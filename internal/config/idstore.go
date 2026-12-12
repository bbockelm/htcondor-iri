package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/bbockelm/htcondor-iri/internal/atomicfile"
)

// idsVersion is the format version of ids.json.
const idsVersion = 1

// idsDocument is ids.json:
//
//	{"version": 1, "ids": {"facility": "<uuid>", "site": "<uuid>", "compute/pool": "<uuid>", ...}}
type idsDocument struct {
	Version int               `json:"version"`
	IDs     map[string]string `json:"ids"`
}

// IDStore is ids.json, the file that keeps every id the deployment has
// published, by key. Writers hold an flock on Path + ".lock" and replace
// the file whole (atomicfile), so processes sharing the file agree.
type IDStore struct {
	Path string
}

// Read returns the stored ids by key; none when the file does not exist.
func (s IDStore) Read() (map[string]string, error) {
	raw, err := os.ReadFile(s.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("resource ids: %w", err)
	}
	var d idsDocument
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, fmt.Errorf("resource ids: %s: %w", s.Path, err)
	}
	if d.Version != idsVersion {
		return nil, fmt.Errorf("resource ids: %s has format version %d; this server reads version %d", s.Path, d.Version, idsVersion)
	}
	if d.IDs == nil {
		d.IDs = map[string]string{}
	}
	owner := map[string]string{}
	for _, k := range slices.Sorted(maps.Keys(d.IDs)) {
		id, err := parseID(d.IDs[k])
		if err != nil {
			return nil, fmt.Errorf("resource ids: %s: %s: %w", s.Path, k, err)
		}
		if k == "" || k != strings.ToLower(k) {
			return nil, fmt.Errorf("resource ids: %s: the key %q is not lower case", s.Path, k)
		}
		if other, dup := owner[id]; dup {
			return nil, fmt.Errorf("resource ids: %s gives %s to both %s and %s", s.Path, id, other, k)
		}
		owner[id] = k
		d.IDs[k] = id
	}
	return d.IDs, nil
}

// update runs fn on the stored ids under the lock and saves them when fn
// reports a change. Nothing is saved when fn fails.
func (s IDStore) update(fn func(ids map[string]string) (bool, error)) error {
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		return fmt.Errorf("resource ids: %w", err)
	}
	unlock, err := atomicfile.Lock(s.Path)
	if err != nil {
		return fmt.Errorf("resource ids: %w", err)
	}
	defer unlock()
	ids, err := s.Read()
	if err != nil {
		return err
	}
	changed, err := fn(ids)
	if err != nil || !changed {
		return err
	}
	raw, err := json.MarshalIndent(idsDocument{Version: idsVersion, IDs: ids}, "", "\t")
	if err != nil {
		return fmt.Errorf("resource ids: %w", err)
	}
	if err := atomicfile.Write(s.Path, append(raw, '\n')); err != nil {
		return fmt.Errorf("resource ids: %w", err)
	}
	return nil
}

// Ensure adds each key of seeds the file does not hold, with its seed, or
// with a random id when another key holds the seed already, and returns
// every stored id and the keys it added.
func (s IDStore) Ensure(seeds map[string]string) (ids map[string]string, added []string, err error) {
	err = s.update(func(stored map[string]string) (bool, error) {
		ids = stored
		taken := map[string]bool{}
		for _, id := range stored {
			taken[id] = true
		}
		for _, k := range slices.Sorted(maps.Keys(seeds)) {
			if _, ok := stored[k]; ok {
				continue
			}
			id := seeds[k]
			if taken[id] {
				id = uuid.NewString()
			}
			stored[k], taken[id] = id, true
			added = append(added, k)
		}
		return len(added) > 0, nil
	})
	if err != nil {
		return nil, nil, err
	}
	return ids, added, nil
}

// ErrIDTaken is a rename onto a key that has an id already.
var ErrIDTaken = errors.New("has an id already")

// Rename moves the id of from to to and returns it, and the id to had,
// which replace discards ("" when it had none); without replace, a key
// that has an id is refused with ErrIDTaken. When the file does not hold
// from, fromID is moved: the id from had without an entry, its derived
// one. Moving an id to a key that already has it changes nothing.
func (s IDStore) Rename(from, to, fromID string, replace bool) (id, replaced string, err error) {
	err = s.update(func(ids map[string]string) (bool, error) {
		id = fromID
		if v, ok := ids[from]; ok {
			id = v
		}
		if id == "" {
			return false, fmt.Errorf("%s has no id in %s", from, s.Path)
		}
		if cur, ok := ids[to]; ok {
			if cur == id {
				delete(ids, from)
				return true, nil
			}
			if !replace {
				return false, fmt.Errorf("%s %w in %s (%s)", to, ErrIDTaken, s.Path, cur)
			}
			replaced = cur
		}
		for k, v := range ids {
			if v == id && k != from {
				return false, fmt.Errorf("%s is %s's id in %s", id, k, s.Path)
			}
		}
		delete(ids, from)
		ids[to] = id
		return true, nil
	})
	return id, replaced, err
}
