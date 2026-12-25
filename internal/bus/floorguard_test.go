package bus

import (
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/ericfitz/agentbus/internal/config"
)

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// drainingAtFloor17 builds a database whose drain is draining and whose
// user_version and floor are 17, so the real 17-to-18 step raises the floor.
func drainingAtFloor17(t *testing.T) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	b, err := Open(cfg, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.RegisterSession(RegisterOptions{Name: "Sam", Context: "repo", Resume: true}); err != nil {
		t.Fatal(err)
	}
	if _, started, err := b.StartDrain("1"); err != nil || !started {
		t.Fatalf("StartDrain started=%v err=%v", started, err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	db := rawDB(t, cfg)
	setFloorState(t, db, 17, 17)
	return cfg
}

func setFloorState(t *testing.T, db *sql.DB, userVersion, floor int) {
	t.Helper()
	mustExec(t, db, "PRAGMA user_version = "+strconv.Itoa(userVersion))
	mustExec(t, db, "UPDATE meta SET value="+strconv.Itoa(floor)+" WHERE key='min_compatible_schema'")
}

func userVersionAndFloor(t *testing.T, db *sql.DB) (uv, floor int) {
	t.Helper()
	if err := db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT value FROM meta WHERE key='min_compatible_schema'").Scan(&floor); err != nil {
		t.Fatal(err)
	}
	return uv, floor
}

func openClose(t *testing.T, cfg config.Config) error {
	t.Helper()
	b, err := Open(cfg, quietLog())
	if err == nil {
		_ = b.Close()
	}
	return err
}

func TestFloorGuardRefusesWhileDraining(t *testing.T) {
	cfg := drainingAtFloor17(t)
	db := rawDB(t, cfg)
	var id, deadline int64
	if err := db.QueryRow("SELECT drain_id, deadline_at FROM upgrade_drain WHERE id=1").Scan(&id, &deadline); err != nil {
		t.Fatal(err)
	}
	err := openClose(t, cfg)
	if !errors.Is(err, ErrUpgradeDraining) {
		t.Fatalf("Open = %v, want ErrUpgradeDraining", err)
	}
	if errors.Is(err, ErrRestartRequired) || errors.Is(err, ErrUpgradeInProgress) {
		t.Fatalf("refusal also matches another sentinel: %v", err)
	}
	var de *DrainOpenError
	if !errors.As(err, &de) {
		t.Fatalf("not a *DrainOpenError: %v", err)
	}
	if de.Floor != 17 || de.NewFloor != minCompatibleSchema || de.DrainID != id || de.DeadlineAt != deadline {
		t.Fatalf("DrainOpenError = %+v, want floor 17 -> %d, drain %d, deadline %d", de, minCompatibleSchema, id, deadline)
	}
	if uv, floor := userVersionAndFloor(t, db); uv != 17 || floor != 17 {
		t.Fatalf("user_version=%d floor=%d, want 17 and 17 (nothing written)", uv, floor)
	}
}

func TestFloorGuardAllowsFinalAndNone(t *testing.T) {
	for _, phase := range []string{"final", "none"} {
		t.Run(phase, func(t *testing.T) {
			cfg := drainingAtFloor17(t)
			db := rawDB(t, cfg)
			mustExec(t, db, "UPDATE upgrade_drain SET phase='"+phase+"' WHERE id=1")
			if err := openClose(t, cfg); err != nil {
				t.Fatal(err)
			}
			if uv, floor := userVersionAndFloor(t, db); uv != schemaVersion || floor != minCompatibleSchema {
				t.Fatalf("user_version=%d floor=%d, want schemaVersion and %d", uv, floor, minCompatibleSchema)
			}
		})
	}
}

func TestFloorGuardLiftsAtDeadline(t *testing.T) {
	cfg := drainingAtFloor17(t)
	db := rawDB(t, cfg)
	mustExec(t, db, "UPDATE upgrade_drain SET deadline_at=1 WHERE id=1")
	if err := openClose(t, cfg); err != nil {
		t.Fatal(err)
	}
	if uv, floor := userVersionAndFloor(t, db); uv != schemaVersion || floor != minCompatibleSchema {
		t.Fatalf("user_version=%d floor=%d, want schemaVersion and %d", uv, floor, minCompatibleSchema)
	}
}

func TestFloorGuardIgnoresMigrationThatKeepsFloor(t *testing.T) {
	cfg := drainingAtFloor17(t)
	db := rawDB(t, cfg)
	setFloorState(t, db, 17, minCompatibleSchema)
	if err := openClose(t, cfg); err != nil {
		t.Fatal(err)
	}
	if uv, floor := userVersionAndFloor(t, db); uv != schemaVersion || floor != minCompatibleSchema {
		t.Fatalf("user_version=%d floor=%d, want schemaVersion and %d", uv, floor, minCompatibleSchema)
	}
}

func TestFloorGuardCoversUpsertWithoutMigration(t *testing.T) {
	cfg := drainingAtFloor17(t)
	db := rawDB(t, cfg)
	setFloorState(t, db, schemaVersion, 17)
	err := openClose(t, cfg)
	if !errors.Is(err, ErrUpgradeDraining) {
		t.Fatalf("Open = %v, want ErrUpgradeDraining", err)
	}
	if uv, floor := userVersionAndFloor(t, db); uv != schemaVersion || floor != 17 {
		t.Fatalf("user_version=%d floor=%d, want schemaVersion and 17 (floor not raised)", uv, floor)
	}
}

// A schema 18 database with floor 17 (a development database) and no drain:
// Open raises the floor through the schema DDL's upsert.
func TestOpenRaisesFloorOnSchema18Floor17(t *testing.T) {
	cfg := drainingAtFloor17(t)
	db := rawDB(t, cfg)
	mustExec(t, db, "UPDATE upgrade_drain SET phase='none' WHERE id=1")
	setFloorState(t, db, schemaVersion, 17)
	if err := openClose(t, cfg); err != nil {
		t.Fatal(err)
	}
	if uv, floor := userVersionAndFloor(t, db); uv != schemaVersion || floor != minCompatibleSchema {
		t.Fatalf("user_version=%d floor=%d, want schemaVersion and %d", uv, floor, minCompatibleSchema)
	}
}

// Not parallel: it replaces migrateHook.
func TestFloorGuardUnderMigrationLock(t *testing.T) {
	cfg := drainingAtFloor17(t)
	db := rawDB(t, cfg)
	mustExec(t, db, "UPDATE upgrade_drain SET phase='none' WHERE id=1")
	migrateHook = func(stage string) {
		if stage == "enter" {
			mustExec(t, db, "UPDATE upgrade_drain SET phase='draining' WHERE id=1")
		}
	}
	t.Cleanup(func() { migrateHook = func(string) {} })
	err := openClose(t, cfg)
	if !errors.Is(err, ErrUpgradeDraining) {
		t.Fatalf("Open = %v, want ErrUpgradeDraining", err)
	}
	if uv, floor := userVersionAndFloor(t, db); uv != 17 || floor != 17 {
		t.Fatalf("user_version=%d floor=%d, want 17 and 17", uv, floor)
	}
}

// TestFloorGuardCheckedOncePerMigration (#76, ADR 0037 human decision 13): the
// guard runs under the write lock before any step, so a drain that starts
// while a two-step migration waits keeps both steps from running. Not
// parallel: it replaces migrateHook and migrations[15] and [16].
func TestFloorGuardCheckedOncePerMigration(t *testing.T) {
	cfg := drainingAtFloor17(t)
	db := rawDB(t, cfg)
	mustExec(t, db, "UPDATE upgrade_drain SET phase='none' WHERE id=1")
	setFloorState(t, db, 15, 17)
	orig15, orig16 := migrations[15], migrations[16]
	t.Cleanup(func() { migrations[15], migrations[16] = orig15, orig16 })
	migrations[15] = func(tx *sql.Tx) error {
		_, err := tx.Exec("CREATE TABLE half_done (x INTEGER)")
		return err
	}
	migrations[16] = func(*sql.Tx) error { return nil }
	migrateHook = func(stage string) {
		if stage == "enter" {
			mustExec(t, db, "UPDATE upgrade_drain SET phase='draining' WHERE id=1")
		}
	}
	t.Cleanup(func() { migrateHook = func(string) {} })
	err := openClose(t, cfg)
	if !errors.Is(err, ErrUpgradeDraining) {
		t.Fatalf("Open = %v, want ErrUpgradeDraining", err)
	}
	var has int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name='half_done'").Scan(&has); err != nil || has != 0 {
		t.Fatalf("half_done exists after a refused migration: %d, %v", has, err)
	}
	if uv, _ := userVersionAndFloor(t, db); uv != 15 {
		t.Fatalf("user_version = %d, want 15", uv)
	}
}

func TestFloorGuardNoDrainTable(t *testing.T) {
	cfg := drainingAtFloor17(t)
	db := rawDB(t, cfg)
	mustExec(t, db, "DROP TABLE upgrade_participants")
	mustExec(t, db, "DROP TABLE upgrade_drain")
	if err := openClose(t, cfg); err != nil {
		t.Fatal(err)
	}
	if uv, floor := userVersionAndFloor(t, db); uv != schemaVersion || floor != minCompatibleSchema {
		t.Fatalf("user_version=%d floor=%d, want schemaVersion and %d", uv, floor, minCompatibleSchema)
	}
}
