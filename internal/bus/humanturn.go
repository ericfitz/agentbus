package bus

import (
	"os"
	"path/filepath"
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
// marker.
func (b *Bus) NoteHumanTurn(as string) error {
	path, err := b.humanTurnPath(as)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(b.humanTurnDir(), 0o700); err != nil {
		return internal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return internal(err)
	}
	return closeInternal(f)
}

// TakeHumanTurn consumes as's marker. It is true only for the caller whose
// os.Remove removed the file, so overlapping takers see at most one true.
func (b *Bus) TakeHumanTurn(as string) bool {
	path, err := b.humanTurnPath(as)
	if err != nil {
		return false
	}
	return os.Remove(path) == nil
}

// clearHumanTurns removes every marker (Reset).
func (b *Bus) clearHumanTurns() error {
	if err := os.RemoveAll(b.humanTurnDir()); err != nil {
		return internal(err)
	}
	return nil
}

func closeInternal(f *os.File) error {
	if err := f.Close(); err != nil {
		return internal(err)
	}
	return nil
}
