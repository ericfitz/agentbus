package bus

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/ericfitz/agentbus/internal/config"
)

// DrainControl reads and shortens a drain without migrating the database. It
// exists for a build whose Open refuses the database (the floor guard): it
// runs no DDL, no VACUUM and no PRAGMA user_version assignment, and its only
// write is the one UPDATE in Force. It names only schema-17 columns of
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
	// Opening a missing file creates it, so check first.
	path, err := dsnFilePath(dsn)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("no agentbus database to control: %w", err)
	}
	db, err := openDB(dsn)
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

// dsnFilePath returns the file path a "file:" DSN from SQLiteDSN names.
func dsnFilePath(dsn string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", err
	}
	p := u.Path
	// A Windows path is file:///C:/...; drop the slash sqliteURIPath added.
	if len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	return filepath.FromSlash(p), nil
}

// Close releases the database.
func (c *DrainControl) Close() error { return c.db.Close() }

// Status reads the drain without advancing it. Live means the session's
// heartbeat is within attachmentExpiryMs of now (no sleep/wake grace); Old is
// always false.
func (c *DrainControl) Status() (DrainStatus, error) {
	var st DrainStatus
	for range 3 {
		r, err := readDrainRow(c.db)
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
		rows, err := c.db.Query("SELECT sender, ready_at, ready_text FROM upgrade_participants ORDER BY sender")
		if err != nil {
			return DrainStatus{}, internal(err)
		}
		for rows.Next() {
			var p partRow
			if err := rows.Scan(&p.sender, &p.readyAt, &p.reply); err != nil {
				_ = rows.Close()
				return DrainStatus{}, internal(err)
			}
			st.Participants = append(st.Participants, DrainParticipant{
				Sender: p.sender, Ready: p.readyAt > 0, ReadyAt: p.readyAt, Reply: p.reply,
				Live: live[p.sender],
			})
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return DrainStatus{}, internal(err)
		}
		again, err := readDrainRow(c.db)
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

// Force brings deadline_at forward to now for drain drainID and writes
// nothing else. It never moves a deadline later, so a repeat is a no-op that
// succeeds. Every older build's drain poll then flips the drain and sends the
// final DMs. It returns ErrDrainMoved when drainID is not the draining drain.
func (c *DrainControl) Force(drainID int64) error {
	res, err := c.db.Exec("UPDATE upgrade_drain SET deadline_at = min(deadline_at, ?) WHERE id=1 AND phase='draining' AND drain_id=?",
		time.Now().UnixMilli(), drainID)
	if err != nil {
		return internal(err)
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
