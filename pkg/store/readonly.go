package store

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// ReadOnly is a save file opened by OpenReadOnly.
type ReadOnly struct {
	*SQLite
	DB *sql.DB // for queries that SQLite has no method for; it refuses to write
}

// OpenReadOnly opens a save file without changing a byte of it or of its -wal
// file, whether its run is over, still going on or has crashed. Only the -shm
// file, which SQLite can always make again, may change.
//
// Where SQLite cannot work beside the file, as in a directory that may not be
// written to, it reads a private copy that Close removes.
func OpenReadOnly(dbPath string) (*ReadOnly, error) {
	s, err := OpenSQLite(dbPath, SQLiteOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	return &ReadOnly{SQLite: s, DB: s.db}, nil
}

func openReadOnly(path string, opts SQLiteOptions) (*SQLite, error) {
	s, err := openProbed(path, opts)
	if err == nil || !needsCopy(err) {
		return s, err
	}
	dir, cerr := os.MkdirTemp("", "age-read-") // mode 0700
	if cerr != nil {
		return nil, errors.Join(err, cerr)
	}
	to := filepath.Join(dir, "copy.sqlite")
	if cerr = copySave(path, to); cerr == nil {
		s, cerr = openProbed(to, opts)
	}
	if cerr != nil {
		return nil, errors.Join(err, cerr, os.RemoveAll(dir))
	}
	s.temp = dir
	return s, nil
}

// openProbed also reads from the file, which is when SQLite finds out whether it can.
func openProbed(path string, opts SQLiteOptions) (*SQLite, error) {
	s, err := openSQLite(path, opts)
	if err != nil {
		return nil, err
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master`).Scan(&n); err != nil {
		s.db.Close()
		return nil, fmt.Errorf("store: opening %s: %w", path, err)
	}
	return s, nil
}

// needsCopy tells whether SQLite refused to open a file because it could not
// write beside it.
func needsCopy(err error) bool {
	var e *sqlite.Error
	if !errors.As(err, &e) {
		return false
	}
	code := e.Code() & 0xff // without the extension
	return code == sqlite3.SQLITE_CANTOPEN || code == sqlite3.SQLITE_READONLY
}

func (s *SQLite) removeCopy() error {
	if s.temp == "" {
		return nil
	}
	return os.RemoveAll(s.temp)
}

// copySave copies a save file and its -wal. Should its run write to it meanwhile,
// it starts again.
func copySave(from, to string) error {
	const wal = "-wal"
	look := func() (state [2]string, err error) {
		for i, suffix := range []string{"", wal} {
			info, serr := os.Stat(from + suffix)
			if suffix == wal && errors.Is(serr, os.ErrNotExist) {
				continue
			}
			if serr != nil {
				return state, serr
			}
			state[i] = fmt.Sprint(info.Size(), info.ModTime().UnixNano())
		}
		return state, nil
	}
	for range 5 {
		before, err := look()
		if err != nil {
			return err
		}
		os.Remove(to + wal)
		if err := copyFile(from, to); err != nil {
			return err
		}
		if before[1] != "" {
			if err := copyFile(from+wal, to+wal); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if after, err := look(); err != nil || after == before {
			return err
		}
	}
	return fmt.Errorf("store: %s keeps changing while it is copied", from)
}

func copyFile(from, to string) (err error) {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, out.Close()) }()
	_, err = io.Copy(out, in)
	return err
}
