package bus

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"
)

// Human-turn markers (#84): the file <data dir>/humanturn/<encoded identity>.
// The Codex UserPromptSubmit hook notes one when a person types a prompt; the
// wake bridge takes it to learn that its headless wake streak may restart.
// Existence is the whole state, like a park file, so the schema is unchanged.

func (b *Bus) humanTurnDir() string { return filepath.Join(b.cfg.DataDirectory, "humanturn") }

func (b *Bus) humanTurnPath(as string) (string, error) {
	if err := NameRule(as); err != nil {
		return "", errf("validation", false, "name %v", err)
	}
	return filepath.Join(b.humanTurnDir(), parkFileName(as)), nil
}

// NoteHumanTurn records that a person prompted as. Noting twice leaves one
// marker; each note sets its mtime to now, which TakeHumanTurnAt reports as
// the time of the person's latest prompt.
func (b *Bus) NoteHumanTurn(as string) error {
	path, err := b.humanTurnPath(as)
	if err != nil {
		return err
	}
	if err := b.mkMarkerDir(b.humanTurnDir()); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrNotExist) {
		// Reset removed the directory after MkdirAll: make it once more.
		if err := b.mkMarkerDir(b.humanTurnDir()); err != nil {
			return err
		}
		f, err = os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	}
	if err != nil {
		return internal(err)
	}
	if err := f.Close(); err != nil {
		return internal(err)
	}
	now := b.Now()
	// A Reset that removes the marker now has cleared it; nothing to stamp.
	if err := os.Chtimes(path, now, now); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return internal(err)
	}
	return nil
}

// mkMarkerDir makes dir (and parents) for a marker file, then calls the
// afterMarkerDir seam.
func (b *Bus) mkMarkerDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return internal(err)
	}
	if b.afterMarkerDir != nil {
		b.afterMarkerDir()
	}
	return nil
}

// TakeHumanTurn consumes as's marker. It is true only for the caller whose
// os.Remove removed the file, so overlapping takers see at most one true.
func (b *Bus) TakeHumanTurn(as string) bool {
	_, ok := b.TakeHumanTurnAt(as)
	return ok
}

// takeSeq makes each take's claim name unique within this process.
var takeSeq atomic.Uint64

// TakeHumanTurnAt is TakeHumanTurn plus the marker's mtime (the latest note).
// ok is true only for the caller that claimed the marker. The claim is a
// rename to a name unique to the caller, not a bare os.Remove: on APFS
// several overlapping unlinks of one path can all report success, while
// exactly one rename of it does. The claimed file is then statted for its
// mtime (now when that fails) and removed.
func (b *Bus) TakeHumanTurnAt(as string) (at time.Time, ok bool) {
	path, err := b.humanTurnPath(as)
	if err != nil {
		return time.Time{}, false
	}
	claimed := fmt.Sprintf("%s.take-%d-%d", path, os.Getpid(), takeSeq.Add(1))
	if os.Rename(path, claimed) != nil {
		return time.Time{}, false
	}
	at = b.Now()
	if fi, err := os.Stat(claimed); err == nil {
		at = fi.ModTime()
	}
	_ = os.Remove(claimed)
	return at, true
}

// clearHumanTurns removes every marker (Reset).
func (b *Bus) clearHumanTurns() error {
	if err := os.RemoveAll(b.humanTurnDir()); err != nil {
		return internal(err)
	}
	return nil
}
