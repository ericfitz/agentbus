// Package bus is the whole Agentbus data layer: one SQLite file, opened directly
// by every MCP adapter process. There is no daemon.
package bus

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/procs"
)

const (
	attachmentExpiryMs  = 30_000
	receivePollInterval = 250 * time.Millisecond
)

// WaitPollInterval is slower than receive's: a parked `agentbus wait` or
// `watch` process may sit for hours, and nothing downstream needs sub-second
// wake-up. A var so tests do not wait seconds.
var WaitPollInterval = time.Second

// Bus is a handle on the database. Open returns the base bus; WithContext
// returns a view that shares the base bus's state (core) and differs only in
// the ctx its statements run under. Every method uses b.db, which is a ctxDB:
// a Background one behaves as a bare *sql.DB did.
type Bus struct {
	*core
	db   ctxDB
	view bool // made by WithContext: Close leaves the database to the base bus
}

// core is the state every view of one opened bus shares. It holds mutexes by
// value, so it is never copied: views share the pointer.
type core struct {
	sqldb *sql.DB
	cfg   config.Config
	log   *slog.Logger
	// failLog rate-limits repeated identical background-failure warnings.
	failLog failLimiter
	owner   string

	// leaseKind and leaseVersion identify this process in the maintenance
	// lease (SetLeaseIdentity); the lease ranks them.
	leaseKind  LeaseKind
	leaseTaken atomic.Bool // this process has held the lease; Close releases only then
	// codexLeaseTaken is leaseTaken for the codex-wake lease.
	codexLeaseTaken atomic.Bool
	leaseVersion    string
	// harness is the harness process SetHarness recorded, stamped on every
	// session this process registers (ADR 0017); zero when unknown.
	harness procs.Ref
	// guarded, guardHarness and guardMisses are GuardWaits' state: the harness
	// a wait belongs to and the count of consecutive polls without a live row.
	guardMu      sync.Mutex
	guarded      bool
	guardHarness procs.Ref
	guardMisses  int
	upgradeGuard bool // GuardUpgrade was called
	// drainOwned holds the participant names whose rows this process owned
	// at a DrainExit call during a drain (guarded by guardMu).
	drainOwned   map[string]struct{}
	drainOwnedID int64 // the drain drainOwned belongs to
	// afterPeek is a test seam: Wait and WaitAbove call it right after each
	// peek, so a test can change the world between the peek and what follows.
	afterPeek func()
	// afterDrainStatusRead is a test seam: readDrainStatus calls it after its
	// third read, before the consistency check.
	afterDrainStatusRead func()
	// afterMarkerDir is a test seam: NoteHumanTurn and Park call it after each
	// MkdirAll of their marker directory, so a test can play Reset's removal.
	afterMarkerDir func()
	// afterParkTemp is a test seam: Park calls it after closing its temp file.
	afterParkTemp func()

	// drainRowReads counts readDrainRow calls; a test reads its delta to pin
	// how many drain-row reads one poll makes.
	drainRowReads atomic.Int64
	// remembered is the row this process last wrote for each name it
	// registered, so it can put a swept row back (ADR 0022). Guarded by
	// rememberedMu: Heartbeat runs on a background goroutine.
	rememberedMu sync.Mutex
	remembered   map[string]sessionRow
	// afterRegisterCommit is a test seam, called right after Register commits.
	afterRegisterCommit func()
	// observer is the identity SetObserver granted DM-inbox read/subscribe
	// access to everywhere, set once before use so no lock guards it.
	observer string
	// openedAt is when this process opened the bus (unix ms): a drain asks
	// every process opened at or before its final_at to stop.
	openedAt int64
	// Now is the clock; tests override it.
	Now func() time.Time
	// Mono is the monotonic clock, as time since an arbitrary start. It stops
	// while the machine sleeps where Now does not, which is how a wake is
	// noticed (ADR 0023). Tests override it to advance the two separately.
	Mono func() time.Duration
	// clock is the last sample noteClock took, guarded by clockMu: the
	// heartbeat goroutine and tool calls sample concurrently.
	clockMu sync.Mutex
	clock   clockSample

	limits   *limiter
	embedder *embedder
	embedMu  sync.Mutex
	// embedCtx is canceled by Close so an in-flight embedding pass (embedSoon's
	// or the maintenance tick's) stops instead of holding Close for up to a
	// request timeout.
	embedCtx    context.Context
	embedCancel context.CancelFunc

	// hookMu serializes inspection hook runs within this process (spec:
	// "serial within a process, concurrent across processes"). Held only
	// across a hook's own Start..Wait, never while a DB transaction is open.
	hookMu sync.Mutex

	// pollMu guards emptyWaits, the polling guard's per-identity count of
	// consecutive empty waited receives (see notePoll).
	pollMu     sync.Mutex
	emptyWaits map[string]int
	// keyLocks serializes operations sharing the same (sender, idempotency
	// key) process-local, keyed by lockKey, so two concurrent calls with an
	// identical key cannot both miss the receipt check and both run the
	// inspection hook before either commits.
	keyLocks sync.Map // string -> *sync.Mutex

	budgetOverride int64 // tests only
	// inspectCalls counts calls to the inspect hook (tests only). atomic:
	// Send/Edit/Delete run concurrently in production.
	inspectCalls atomic.Int64
	// incompatible holds the min_compatible_schema floor once it exceeds
	// schemaVersion (checkCompatible): this process is too old for the
	// database and must be restarted. Zero while compatible.
	incompatible atomic.Int64
}

// minCompatible reads the min_compatible_schema floor from meta. found is
// false when the table or the row is missing; any other read failure, an
// unparsable value included, is err.
func minCompatible(db queryRower) (v int, found bool, err error) {
	var s string
	if err := db.QueryRow("SELECT value FROM meta WHERE key='min_compatible_schema'").Scan(&s); err != nil {
		if errors.Is(err, sql.ErrNoRows) || strings.Contains(err.Error(), "no such table") {
			return 0, false, nil
		}
		return 0, false, err
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, false, fmt.Errorf("min_compatible_schema value %q is not an integer", s)
	}
	return n, true, nil
}

// floorGuard refuses an Open that would raise the min_compatible_schema floor
// (this build's minCompatibleSchema is above the stored one) while the upgrade
// drain is draining and its deadline has not passed (ADR 0037, ruling 16).
// Anything it cannot read, a database without upgrade_drain included, is no
// drain: it fails open. now is Unix milliseconds.
func floorGuard(q queryRower, now int64) error {
	floor, _, err := minCompatible(q)
	if err != nil || floor >= minCompatibleSchema {
		return nil
	}
	var id, deadline int64
	var phase string
	if err := q.QueryRow("SELECT drain_id, phase, deadline_at FROM upgrade_drain WHERE id=1").Scan(&id, &phase, &deadline); err != nil {
		return nil
	}
	if DrainPhase(phase) != DrainDraining || now >= deadline {
		return nil
	}
	return &DrainOpenError{DrainID: id, DeadlineAt: deadline, Floor: floor, NewFloor: minCompatibleSchema}
}

// checkCompatible records the floor in incompatible when a newer binary has
// raised it past this binary's schema. The flag is never cleared. It logs one
// warning on the transition and a rate-limited one when the floor cannot be
// read.
func (b *Bus) checkCompatible() {
	v, found, err := minCompatible(b.db)
	if err != nil {
		b.warnLimited("floor:"+normText(err.Error()), "read min_compatible_schema", "err", err)
		return
	}
	if !found || v <= schemaVersion {
		return
	}
	if b.incompatible.CompareAndSwap(0, int64(v)) {
		b.log.Warn(fmt.Sprintf("restart required: database needs schema %d, this process has %d", v, schemaVersion))
		return
	}
	b.incompatible.Store(int64(v))
}

// restartRefusal re-reads the floor and returns the restart_required refusal
// once it exceeds this build's schema; a wait calls it on every pass.
func (b *Bus) restartRefusal() error {
	b.checkCompatible()
	return b.errRestartRequired()
}

// errRestartRequired is the refusal returned while incompatible is set.
func (b *Bus) errRestartRequired() error {
	v := b.incompatible.Load()
	if v == 0 {
		return nil
	}
	return errf("restart_required", false, "this agentbus process (schema %d) is too old for the database (needs schema %d or newer); restart your harness so it loads the upgraded agentbus", schemaVersion, v)
}

// lockKey returns an unlock func for the process-local critical section
// shared by all keyed Send/EditMemory/DeleteMemory calls for (sender, key).
// The operation kind is deliberately not part of the key: two different
// operations reusing the same idempotency key must still serialize, so the
// resulting fingerprint conflict (receipts.go) is found after one commits,
// not raced. Callers acquire it before their preflight receipt read and
// release (via defer) on every return path through commit.
//
// ponytail: entries in keyLocks are never removed, so it grows with the
// number of distinct (sender, key) pairs a process ever sees. Add reference
// counting if a long-running process sees enough distinct keys for this to
// matter; receipts themselves already expire after receipt_retention_minutes.
func (b *Bus) lockKey(sender, key string) func() {
	v, _ := b.keyLocks.LoadOrStore(sender+"\x00"+key, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// dsnTestPragmas is extra "&_pragma=..." text appended to every DSN. It must
// stay empty outside _test.go files: only internal/bus tests assign it (to
// skip the per-commit flush), and TestBusDSNOutsideBusTestsIsProduction in
// internal/cli pins that other binaries get the production DSN.
var dsnTestPragmas string

// SQLiteDSN builds the "file:" URI DSN for the agentbus.db file inside
// dataDir, using net/url so a directory name containing '?', '#', or '%'
// (which change a naively-concatenated DSN's meaning: '?' starts query
// parameters, '#' a fragment) is properly percent-encoded into the URI's
// path component instead. Exported so tests that open the same on-disk
// file directly (bypassing Open) build an identical, correct DSN. The
// connection parameters (_txlock, _pragma...) are fixed and go in
// RawQuery verbatim: modernc.org/sqlite parses each _pragma value as a
// literal "PRAGMA ..." statement via url.ParseQuery, which treats "(" and
// ")" as ordinary query characters, so they must not be escaped here.
func SQLiteDSN(dataDir string) (string, error) {
	path := filepath.Join(dataDir, "agentbus.db")
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	u := url.URL{
		Scheme:   "file",
		Path:     sqliteURIPath(filepath.ToSlash(abs)),
		RawQuery: "_txlock=immediate&_pragma=busy_timeout(" + strconv.Itoa(busyTimeoutMs) + ")&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)" + dsnTestPragmas,
	}
	return u.String(), nil
}

// sqliteURIPath turns a slash-separated absolute path into a URI path. A
// Windows path (C:/...) gains a leading slash so the DSN reads
// file:///C:/...; without it url.URL writes file://C:..., and SQLite parses
// C: as the URI authority and refuses it. A UNC path (//server/share/...)
// becomes file:////server/share/..., which is untested.
func sqliteURIPath(slashed string) string {
	if strings.HasPrefix(slashed, "/") {
		return slashed
	}
	return "/" + slashed
}

// Open opens the bus with no deadline on any wait: Background behavior, as
// every caller had before OpenContext.
func Open(cfg config.Config, log *slog.Logger) (*Bus, error) {
	return OpenContext(context.Background(), cfg, log)
}

// OpenContext is Open with ctx bounding its own waits for the write lock and
// its standalone statements (the schema statement is where a held lock
// blocks). A ctx that ends returns the "gave up waiting" error. The returned
// bus is the Background one; use WithContext for a per-call view. A canceled
// Open may leave a prefix of the IF NOT EXISTS schema applied; the next Open
// runs all of it again. migrate stays on Background.
func OpenContext(ctx context.Context, cfg config.Config, log *slog.Logger) (*Bus, error) {
	if ctx == nil {
		panic("bus: OpenContext called with a nil context")
	}
	b, err := openBus(ctx, cfg, log)
	if err != nil {
		var ae *Error
		if !errors.As(err, &ae) {
			err = waitErr(err)
		}
		return nil, err
	}
	return b, nil
}

func openBus(ctx context.Context, cfg config.Config, log *slog.Logger) (*Bus, error) {
	if err := os.MkdirAll(cfg.DataDirectory, 0o700); err != nil {
		return nil, err
	}
	if err := checkBoundary(cfg.DataDirectory); err != nil {
		return nil, err
	}
	dsn, err := SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		return nil, err
	}
	db, err := openDB(dsn)
	if err != nil {
		return nil, err
	}
	cdb := ctxDB{db: db, ctx: ctx}
	// A6: user_version records the schema this database was created with.
	// Read it before touching the file (no DDL, no VACUUM) so an older binary
	// opening a database a newer binary already stamped fails loudly and
	// leaves it untouched instead of creating stale objects in it; a fresh
	// (0) database gets stamped, an older one is migrated (migrate.go).
	var uv int
	newer := false // a newer database whose floor this binary meets
	if err := cdb.QueryRow("PRAGMA user_version").Scan(&uv); err != nil {
		_ = db.Close()
		return nil, err
	}
	if uv > 0 && uv <= schemaVersion {
		if err := floorGuard(cdb, time.Now().UnixMilli()); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	switch {
	case uv > schemaVersion:
		v, found, err := minCompatible(cdb)
		if err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("reading min_compatible_schema: %w", err)
		}
		if found && v <= schemaVersion {
			newer = true
			break
		}
		_ = db.Close()
		msg := fmt.Sprintf("database schema version %d is newer than this binary supports (schema version %d)", uv, schemaVersion)
		if found {
			return nil, &restartOpenError{msg: msg}
		}
		return nil, errors.New(msg)
	case uv == 0:
		if _, err := cdb.Exec(fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
			_ = db.Close()
			return nil, err
		}
	case uv < schemaVersion:
		if cerr := ctx.Err(); cerr != nil {
			_ = db.Close()
			return nil, waitErr(cerr) // do not start a migration past the deadline
		}
		if err := migrate(db); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	// auto_vacuum only takes effect via VACUUM; WAL mode above already wrote
	// page 1, so a plain PRAGMA on a fresh file is silently ignored. Convert
	// once (VACUUM is a no-op cost-wise on an empty/small database) and skip
	// on later opens once the mode has stuck. A deadline-bound Open (a hook)
	// skips the conversion: VACUUM rewrites the whole file and would let a hook
	// run past its deadline on a large legacy database (ruling 11). The next
	// Background Open converts; only incremental_vacuum in maintenance depends
	// on the mode, and no hook runs maintenance. The PRAGMA and VACUUM below
	// rely on database/sql handing back the same pooled connection across these
	// sequential calls (true today: Open runs before any other goroutine
	// touches db); pin an explicit *sql.Conn here if Open is ever made to run
	// concurrently with other queries on this db.
	if ctx.Done() == nil {
		var av int
		if err := cdb.QueryRow("PRAGMA auto_vacuum").Scan(&av); err != nil {
			_ = db.Close()
			return nil, err
		}
		if av != 2 {
			if _, err := cdb.Exec("PRAGMA auto_vacuum = INCREMENTAL"); err != nil {
				_ = db.Close()
				return nil, err
			}
			if _, err := cdb.Exec("VACUUM"); err != nil {
				_ = db.Close()
				return nil, err
			}
		}
	}
	// No DDL against a schema this binary does not know.
	if !newer {
		if _, err := cdb.Exec(schema); err != nil {
			_ = db.Close()
			var ae *Error
			if errors.As(err, &ae) {
				return nil, ae // a ctx give-up: the message already says it all
			}
			return nil, fmt.Errorf("schema: %w", err)
		}
	}
	owner, err := randomToken()
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	b := &Bus{core: &core{sqldb: db, cfg: cfg, log: log, owner: owner, leaseKind: LeaseKindMCP, Now: time.Now, Mono: monotonicSinceStart, openedAt: time.Now().UnixMilli()}, db: cdb}
	b.limits = newLimiter(cfg)
	b.embedCtx, b.embedCancel = context.WithCancel(context.Background())
	if cfg.EmbeddingEndpoint != "" {
		e, err := newEmbedder(cfg)
		if err != nil {
			_ = db.Close()
			return nil, err
		}
		b.embedder = e
	}
	if err := b.ensureDefaults(); err != nil {
		_ = db.Close()
		if cerr := ctx.Err(); cerr != nil {
			return nil, waitErr(cerr) // ruling 6: a ctx that ended here maps like any other give-up
		}
		return nil, err
	}
	// A process that opens once final_at is set opened after the flip, even
	// if the clock has stepped back since (ADR 0037 ruling 3). A read error
	// leaves openedAt as it is. The residual: a process that opened before the
	// flip, with the clock then stepped back below its openedAt, is not
	// drained; TestOpenedBeforeFlipWithClockBackIsNotDrained pins it.
	//
	// Advance an overdue drain first, so a process that opens when the drain
	// is due makes the flip itself and the clamp below puts its open after
	// it; otherwise the first reader's flip would count this process as one
	// the drain asked to stop (ADR 0037 ruling 3). The error is ignored on
	// purpose: on a failure (a held write lock, a canceled ctx) Open goes on
	// with the row it reads, and a later advance retries. Overlapping opens
	// are safe: flipFinal and endFinal are conditional updates, so one
	// opener makes each transition and every opener reads the row after its
	// own attempt.
	_, _ = b.advanceDrain()
	r, derr := scanDrainRow(cdb)
	if derr == nil && r.finalAt > 0 {
		b.openedAt = max(b.openedAt, r.finalAt+1)
	}
	if cerr := ctx.Err(); cerr != nil && derr != nil {
		// The read that sets openedAt was cut short: do not hand back a bus
		// that skipped the bump.
		_ = db.Close()
		return nil, waitErr(cerr)
	}
	b.db = ctxDB{db: db, ctx: context.Background()}
	return b, nil
}

// Close waits for any in-flight background embedSoon pass to finish before
// closing the database, so that goroutine never runs its final query against
// an already-closed *sql.DB.
//
// Close on a view made by WithContext does nothing: the base bus owns the
// database and the lease, and closing them under another caller's feet is
// never what a per-request view wants.
func (b *Bus) Close() error {
	if b.view {
		return nil
	}
	b.embedCancel() // an in-flight pass ends promptly; its inserts are skipped
	b.embedMu.Lock()
	defer b.embedMu.Unlock()
	b.flushFailLog() // after in-flight embeds have stopped
	// Release the lease only if this process holds it, so a process that lost
	// it never clears the new holder. last_tick_at stays for the health check.
	// Read-only commands never took it and so never write here.
	if b.leaseTaken.Load() {
		_, _ = b.db.Exec("UPDATE leases SET owner='', expires_at=0, holder_version='', holder_kind='', holder_pid=0, holder_owner='' WHERE name='maintenance' AND owner=?", b.owner)
	}
	b.ReleaseCodexWakeLease()
	return b.sqldb.Close()
}

func (b *Bus) nowMs() int64 { return b.Now().UnixMilli() }

// Usage is the space live data occupies: (page_count - freelist_count) * page_size.
func (b *Bus) Usage() (int64, error) {
	var pc, fc, ps int64
	if err := b.db.QueryRow("PRAGMA page_count").Scan(&pc); err != nil {
		return 0, err
	}
	if err := b.db.QueryRow("PRAGMA freelist_count").Scan(&fc); err != nil {
		return 0, err
	}
	if err := b.db.QueryRow("PRAGMA page_size").Scan(&ps); err != nil {
		return 0, err
	}
	return (pc - fc) * ps, nil
}

func randomToken() (string, error) {
	t := make([]byte, 12)
	if _, err := rand.Read(t); err != nil {
		return "", err
	}
	return hex.EncodeToString(t), nil
}
