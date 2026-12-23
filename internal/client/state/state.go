// Package state is the client's local database (bbolt): the sync index, the
// change cursors and the transfer history.
package state

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	bolt "go.etcd.io/bbolt"
)

// Entry is the last state of a path both sides agreed on.
type Entry struct {
	FileID  int64  `json:"f,omitempty"`
	Version int64  `json:"v"`
	IsDir   bool   `json:"d,omitempty"`
	Size    int64  `json:"s,omitempty"`
	MTimeNs int64  `json:"m,omitempty"` // local modification time when synced
	MAC     string `json:"h,omitempty"` // content MAC
	KV      int64  `json:"k,omitempty"` // space key version the MAC was made with (0 means 1)
}

// Record is one finished (or failed) transfer.
type Record struct {
	Time     time.Time     `json:"t"`
	Up       bool          `json:"up"`
	Path     string        `json:"p"`
	Bytes    int64         `json:"b"`           // size of the file
	Sent     int64         `json:"s,omitempty"` // sent or received: compressed and encrypted (0 in older records)
	Duration time.Duration `json:"d"`
	OK       bool          `json:"ok"`
	Err      string        `json:"e,omitempty"`
}

const maxHistory = 5000

var (
	bMeta    = []byte("meta")
	bHistory = []byte("history")
)

type DB struct {
	db      *bolt.DB
	histSeq atomic.Uint64
}

func Open(path string) (*DB, error) {
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 3 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("open state db %s: %w (is another client running?)", path, err)
	}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{bMeta, bHistory} {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return &DB{db: db}, nil
}

func (d *DB) Close() error { return d.db.Close() }

func idxBucket(space int64) []byte { return []byte("idx/" + strconv.FormatInt(space, 10)) }

// Get returns the index entry for a path.
func (d *DB) Get(space int64, path string) (Entry, bool) {
	var e Entry
	ok := false
	d.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(idxBucket(space))
		if b == nil {
			return nil
		}
		if v := b.Get([]byte(path)); v != nil {
			ok = json.Unmarshal(v, &e) == nil
		}
		return nil
	})
	return e, ok
}

func (d *DB) Put(space int64, path string, e Entry) error {
	v, _ := json.Marshal(e)
	return d.db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(idxBucket(space))
		if err != nil {
			return err
		}
		return b.Put([]byte(path), v)
	})
}

// Delete removes path and, if it is a directory, everything below it.
func (d *DB) Delete(space int64, path string) error {
	return d.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(idxBucket(space))
		if b == nil {
			return nil
		}
		if err := b.Delete([]byte(path)); err != nil {
			return err
		}
		prefix := []byte(path + "/")
		c := b.Cursor()
		for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = c.Seek(prefix) {
			if err := c.Delete(); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeletePaths removes just the given paths, in one transaction.
func (d *DB) DeletePaths(space int64, paths []string) error {
	return d.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(idxBucket(space))
		if b == nil {
			return nil
		}
		for _, p := range paths {
			if err := b.Delete([]byte(p)); err != nil {
				return err
			}
		}
		return nil
	})
}

// Under returns path and all entries below it ("" = everything).
func (d *DB) Under(space int64, path string) map[string]Entry {
	out := map[string]Entry{}
	d.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(idxBucket(space))
		if b == nil {
			return nil
		}
		add := func(k, v []byte) {
			var e Entry
			if json.Unmarshal(v, &e) == nil {
				out[string(k)] = e
			}
		}
		if path == "" {
			return b.ForEach(func(k, v []byte) error { add(k, v); return nil })
		}
		if v := b.Get([]byte(path)); v != nil {
			add([]byte(path), v)
		}
		prefix := []byte(path + "/")
		c := b.Cursor()
		for k, v := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, v = c.Next() {
			add(k, v)
		}
		return nil
	})
	return out
}

// TopDirs returns the indexed folders at the top of a space.
func (d *DB) TopDirs(space int64) []string {
	var out []string
	d.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(idxBucket(space))
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var e Entry
			if !bytes.Contains(k, []byte("/")) && json.Unmarshal(v, &e) == nil && e.IsDir {
				out = append(out, string(k))
			}
			return nil
		})
	})
	return out
}

// Count returns the number of indexed entries of a space.
func (d *DB) Count(space int64) (files, dirs int) {
	for _, e := range d.Under(space, "") {
		if e.IsDir {
			dirs++
		} else {
			files++
		}
	}
	return
}

// Reset forgets the index and cursor of every space (after the sync folder
// changed or the account was reset).
func (d *DB) Reset() error {
	return d.db.Update(func(tx *bolt.Tx) error {
		var names [][]byte
		tx.ForEach(func(name []byte, _ *bolt.Bucket) error {
			if strings.HasPrefix(string(name), "idx/") {
				names = append(names, bytes.Clone(name))
			}
			return nil
		})
		for _, n := range names {
			if err := tx.DeleteBucket(n); err != nil {
				return err
			}
		}
		m := tx.Bucket(bMeta)
		c := m.Cursor()
		for k, _ := c.First(); k != nil; k, _ = c.Next() {
			if strings.HasPrefix(string(k), "cursor/") || string(k) == "root" {
				c.Delete()
			}
		}
		return nil
	})
}

// ---- meta ----

func (d *DB) GetMeta(key string) string {
	var v string
	d.db.View(func(tx *bolt.Tx) error {
		v = string(tx.Bucket(bMeta).Get([]byte(key)))
		return nil
	})
	return v
}

func (d *DB) SetMeta(key, value string) error {
	return d.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(bMeta).Put([]byte(key), []byte(value)) })
}

func (d *DB) Cursor(space int64) int64 {
	n, _ := strconv.ParseInt(d.GetMeta("cursor/"+strconv.FormatInt(space, 10)), 10, 64)
	return n
}

func (d *DB) SetCursor(space, seq int64) error {
	return d.SetMeta("cursor/"+strconv.FormatInt(space, 10), strconv.FormatInt(seq, 10))
}

func (d *DB) GetInt(key string) int64 {
	n, _ := strconv.ParseInt(d.GetMeta(key), 10, 64)
	return n
}

func (d *DB) SetInt(key string, v int64) error { return d.SetMeta(key, strconv.FormatInt(v, 10)) }

// ---- history ----

func (d *DB) AddHistory(r Record) error {
	v, _ := json.Marshal(r)
	key := make([]byte, 16)
	binary.BigEndian.PutUint64(key, uint64(r.Time.UnixNano()))
	seq := d.histSeq.Add(1)
	binary.BigEndian.PutUint64(key[8:], seq)
	return d.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bHistory)
		if err := b.Put(key, v); err != nil {
			return err
		}
		// Trim the oldest records now and then (Stats walks the bucket).
		if seq%200 != 1 {
			return nil
		}
		if n := b.Stats().KeyN; n > maxHistory+500 {
			c := b.Cursor()
			for k, _ := c.First(); k != nil && n > maxHistory; k, _ = c.First() {
				c.Delete()
				n--
			}
		}
		return nil
	})
}

// History returns up to limit records, newest first.
func (d *DB) History(limit int) []Record {
	var out []Record
	d.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bHistory).Cursor()
		for k, v := c.Last(); k != nil && len(out) < limit; k, v = c.Prev() {
			var r Record
			if json.Unmarshal(v, &r) == nil {
				out = append(out, r)
			}
		}
		return nil
	})
	return out
}

func (d *DB) ClearHistory() error {
	return d.db.Update(func(tx *bolt.Tx) error {
		if err := tx.DeleteBucket(bHistory); err != nil {
			return err
		}
		_, err := tx.CreateBucket(bHistory)
		return err
	})
}
