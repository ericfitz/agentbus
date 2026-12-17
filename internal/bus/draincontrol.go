package bus

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/ericfitz/agentbus/internal/config"
)

// DrainControl reads and shortens a drain without migrating the database. It
// exists for a build whose Open refuses the database (the floor guard): it
// runs no DDL, no VACUUM and no PRAGMA user_version assignment, and its only
// write is the one UPDATE in CapDeadline. It names only schema-17 columns of
// upgrade_drain, upgrade_participants, sessions and meta.
type DrainControl struct {
	db *sql.DB
}

// OpenDrainControl opens an existing database for drain control. It fails
// when the file or the upgrade_drain table is missing; opening never creates
// either.
func OpenDrainControl(cfg config.Config) (*DrainControl, error) {
	dsn, err := SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		return nil, err
	}
	// The DSN carries _pragma=journal_mode(WAL), applied on every connection.
	// This path assumes the file is already in WAL mode (a full Open of any
	// build set it, and the mode is persistent in the file), so the pragma is
	// a no-op here; on a database that is not in WAL mode it would convert it.
	// Opening a missing file creates it, so check first.
	path, err := dsnFilePath(dsn)
	if err != nil {
		return nil, err
	}
	if _, err := statFile(path); err != nil {
		return nil, fmt.Errorf("no agentbus database to control: %w", err)
	}
	db, err := openDB(dsn + noCreateMode)
	if err != nil {
		return nil, err
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name='upgrade_drain'").Scan(&n); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("read the agentbus database: %w", err)
	}
	if n == 0 {
		_ = db.Close()
		return nil, errors.New("the agentbus database has no upgrade_drain table")
	}
	return &DrainControl{db: db}, nil
}

// FloorCurrent reports whether the database file exists and its stored
// min_compatible_schema is at or above this build's, so no Open of this build
// can be refused by the floor guard (the floor never goes down). It is false
// for a missing file (which it does not create), a missing row or any read
// error.
func FloorCurrent(cfg config.Config) bool {
	dsn, err := SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		return false
	}
	path, err := dsnFilePath(dsn)
	if err != nil {
		return false
	}
	if _, err := statFile(path); err != nil {
		return false // a clear answer without opening
	}
	db, err := openDB(dsn + noCreateMode)
	if err != nil {
		return false
	}
	defer func() { _ = db.Close() }()
	floor, found, err := minCompatible(db)
	return err == nil && found && floor >= minCompatibleSchema
}

// noCreateMode makes SQLite open an existing file read-write and never create
// one, so a file removed after the Stat check is an open error, not a new
// empty database.
const noCreateMode = "&mode=rw"

// statFile is os.Stat; a test replaces it to simulate the file vanishing
// between the check and the open.
var statFile = os.Stat

// dsnFilePath returns the file path a "file:" DSN from SQLiteDSN names.
func dsnFilePath(dsn string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", err
	}
	p := u.Path
	// A Windows path is file:///C:/...; drop the slash sqliteURIPath added.
	// Only on Windows: on a unix host /a:foo is an ordinary absolute path.
	if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	return filepath.FromSlash(p), nil
}

// Close releases the database.
func (c *DrainControl) Close() error { return c.db.Close() }

// Status reads the drain without advancing it. Live means the session's
// heartbeat is within attachmentExpiryMs of now (no sleep/wake grace); Old is
// always false. It is best effort: it reads the row, the live rows and the
// participants, then the row again, and starts over when the drain id, phase
// or final_at moved; after three straddled passes the last, possibly mixed,
// result is returned (readDrainStatus does the same for a Bus).
func (c *DrainControl) Status() (DrainStatus, error) {
	var st DrainStatus
	for range 3 {
		r, err := scanDrainRow(c.db)
		if err != nil {
			return DrainStatus{}, err
		}
		cutoff := time.Now().UnixMilli() - attachmentExpiryMs
		live, err := c.liveSenders(cutoff)
		if err != nil {
			return DrainStatus{}, err
		}
		st = DrainStatus{
			ID: r.id, Phase: r.phase, StartedAt: r.startedAt, DeadlineAt: r.deadlineAt,
			FinalAt: r.finalAt, EndedAt: r.endedAt, StartedBuild: r.build,
			Participants: []DrainParticipant{}, LiveSessions: len(live),
		}
		parts, err := readParticipants(c.db)
		if err != nil {
			return DrainStatus{}, err
		}
		for _, p := range parts {
			st.Participants = append(st.Participants, DrainParticipant{
				Sender: p.sender, Ready: p.readyAt > 0, ReadyAt: p.readyAt, Reply: p.reply,
				Live: live[p.sender],
			})
		}
		again, err := scanDrainRow(c.db)
		if err != nil {
			return DrainStatus{}, err
		}
		if again.id == r.id && again.phase == r.phase && again.finalAt == r.finalAt {
			break
		}
	}
	return st, nil
}

func (c *DrainControl) liveSenders(cutoff int64) (map[string]bool, error) {
	rows, err := c.db.Query("SELECT sender FROM sessions WHERE heartbeat >= ?", cutoff)
	if err != nil {
		return nil, internal(err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, internal(err)
		}
		out[s] = true
	}
	return out, internal(rows.Err())
}

// CapDeadline brings deadline_at forward to at for drain drainID and writes
// nothing else. It never moves a deadline later, so a repeat, or an at past
// the stored deadline, is a no-op that succeeds. Every older build's drain
// poll then flips the drain once the deadline passes and sends the final DMs.
// ctx bounds the wait for the write lock: a spent ctx is a retryable "gave
// up waiting" error. It returns ErrDrainMoved when drainID is not the
// draining drain.
func (c *DrainControl) CapDeadline(ctx context.Context, drainID int64, at time.Time) error {
	res, err := c.db.ExecContext(ctx, "UPDATE upgrade_drain SET deadline_at = min(deadline_at, ?) WHERE id=1 AND phase='draining' AND drain_id=?",
		at.UnixMilli(), drainID)
	if err != nil {
		return internal(waitErr(err))
	}
	n, err := res.RowsAffected()
	if err != nil {
		return internal(err)
	}
	if n == 0 {
		return ErrDrainMoved
	}
	return nil
}
