package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
)

// dbFile is the database's name in the data directory.
const dbFile = "prbot.db"

// makePrivate keeps the data directory, which may have been made by someone
// else with rights for everyone, to the account that runs the bot: the
// database holds the GitHub App key. If the directory isn't the bot's to
// change (a mounted volume, say), the files with secrets still are, and the
// warning says what's left. On Windows these modes mean nothing: the README
// gives the folder's access list.
func makePrivate(dir string) (warning string, err error) {
	if runtime.GOOS == "windows" {
		return "", nil
	}
	// Made here, as SQLite would make it readable by everyone. It gives its
	// other files the database's own mode.
	db := filepath.Join(dir, dbFile)
	f, err := os.OpenFile(db, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		err = f.Close()
	}
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	for _, p := range []string{db, db + "-wal", db + "-shm"} {
		if err := restrict(p, 0o600); err != nil {
			return "", fmt.Errorf("the database can be read by other accounts, and the bot couldn't change that: %w", err)
		}
	}
	if err := restrict(dir, 0o700); err != nil {
		return fmt.Sprintf("other accounts can open the data directory, and the bot couldn't change that (%v); make it private to the account that runs the bot, for example with chmod 700 %s", err, dir), nil
	}
	return "", nil
}

// restrict sets path's mode unless group and others have no rights already.
func restrict(path string, mode fs.FileMode) error {
	fi, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.Mode().Perm()&0o077 == 0 {
		return nil
	}
	return os.Chmod(path, mode)
}
