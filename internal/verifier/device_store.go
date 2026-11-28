package verifier

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const deviceDatabaseName = "devices.sqlite3"

var errDeviceCapacity = errors.New("device capacity reached")

type deviceStore struct {
	db     *sql.DB
	origin string
	root   string
	key    string
}

func openDeviceStore(cfg Config) (*deviceStore, error) {
	cfg, key, _, err := deviceStorage(cfg)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.Root, 0700); err != nil {
		return nil, err
	}
	_ = os.Chmod(cfg.Root, 0700)
	path := filepath.Join(cfg.Root, deviceDatabaseName)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(8)
	store := &deviceStore{db: db, origin: strings.TrimRight(cfg.Origin, "/"), root: cfg.Root, key: key}
	if err := store.initialize(); err != nil {
		db.Close()
		return nil, err
	}
	_ = os.Chmod(path, 0600)
	return store, nil
}

func (s *deviceStore) initialize() error {
	for _, statement := range []string{
		`PRAGMA journal_mode=WAL`,
		`PRAGMA synchronous=NORMAL`,
		`PRAGMA busy_timeout=10000`,
		`CREATE TABLE IF NOT EXISTS devices (
			origin TEXT NOT NULL,
			slot INTEGER NOT NULL,
			identifier BLOB NOT NULL,
			adi_pb BLOB,
			model TEXT NOT NULL DEFAULT '',
			client_info TEXT NOT NULL DEFAULT '',
			user_agent TEXT NOT NULL DEFAULT '',
			uses INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL CHECK(status IN ('idle','in_use','registering')),
			lease_until INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			PRIMARY KEY(origin, slot)
		) WITHOUT ROWID`,
		`CREATE INDEX IF NOT EXISTS devices_pick ON devices(origin, status, uses, slot)`,
		`CREATE TABLE IF NOT EXISTS device_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL) WITHOUT ROWID`,
	} {
		if _, err := s.db.Exec(statement); err != nil {
			return err
		}
	}
	if err := s.ensureProfileColumns(); err != nil {
		return err
	}
	return s.migrateLegacyJSON()
}

func (s *deviceStore) ensureProfileColumns() error {
	rows, err := s.db.Query(`PRAGMA table_info(devices)`)
	if err != nil {
		return err
	}
	columns := map[string]bool{}
	for rows.Next() {
		var cid, notNull, pk int
		var name, kind string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &kind, &notNull, &defaultValue, &pk); err != nil {
			rows.Close()
			return err
		}
		columns[name] = true
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, name := range []string{"model", "client_info", "user_agent"} {
		if !columns[name] {
			if _, err := s.db.Exec(`ALTER TABLE devices ADD COLUMN ` + name + ` TEXT NOT NULL DEFAULT ''`); err != nil {
				return err
			}
		}
	}
	// A profile cannot be invented for an already registered device: Apple saw
	// its original profile. Retire such legacy rows so they are registered again.
	_, err = s.db.Exec(`DELETE FROM devices WHERE model='' OR client_info='' OR user_agent=''`)
	return err
}

func (s *deviceStore) recoverLeases() error {
	// NewPool is created only when no other local task owns the store. Recover
	// rows left behind by a process crash without making read-only Inspect mutate
	// a live pool.
	if _, err := s.db.Exec(`DELETE FROM devices WHERE origin=? AND status='registering'`, s.origin); err != nil {
		return err
	}
	_, err := s.db.Exec(`UPDATE devices SET status='idle', lease_until=0, updated_at=? WHERE origin=? AND status='in_use'`, time.Now().Unix(), s.origin)
	return err
}

func (s *deviceStore) close() error { return s.db.Close() }

func (s *deviceStore) migrateLegacyJSON() error {
	marker := "json-migrated:" + s.origin
	var value string
	if err := s.db.QueryRow(`SELECT value FROM device_meta WHERE key=?`, marker).Scan(&value); err == nil {
		return nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	legacy := filepath.Join(s.root, s.key, "devices")
	if info, statErr := os.Lstat(legacy); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return errors.New("unsafe legacy device storage path")
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	entries, err := os.ReadDir(legacy)
	if errors.Is(err, os.ErrNotExist) {
		_, err = s.db.Exec(`INSERT OR REPLACE INTO device_meta(key,value) VALUES(?,?)`, marker, "0")
		return err
	}
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	imported := 0
	now := time.Now().Unix()
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		slot, err := strconv.Atoi(entry.Name())
		if err != nil || slot < 1 {
			continue
		}
		path := filepath.Join(legacy, entry.Name(), s.key+".json")
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var envelope stateEnvelope
		if json.Unmarshal(data, &envelope) != nil || envelope.Schema != 3 || envelope.Origin != s.origin || envelope.State.ADIPB == nil || !envelope.State.Profile.valid() {
			continue
		}
		identifier, err := base64.StdEncoding.DecodeString(envelope.State.Identifier)
		if err != nil || len(identifier) != 16 {
			continue
		}
		adi, err := base64.StdEncoding.DecodeString(*envelope.State.ADIPB)
		if err != nil || len(adi) == 0 {
			continue
		}
		result, err := tx.Exec(`INSERT OR IGNORE INTO devices(origin,slot,identifier,adi_pb,model,client_info,user_agent,uses,status,lease_until,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,'idle',0,?,?)`, s.origin, slot, identifier, adi, envelope.State.Profile.Model, envelope.State.Profile.ClientInfo, envelope.State.Profile.UserAgent, max(0, envelope.Uses), now, now)
		if err != nil {
			return err
		}
		if count, _ := result.RowsAffected(); count > 0 {
			imported++
		}
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO device_meta(key,value) VALUES(?,?)`, marker, strconv.Itoa(imported)); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *deviceStore) snapshot(maxUses int) (Snapshot, error) {
	query := `SELECT
		COALESCE(SUM(CASE WHEN status IN ('idle','in_use') THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN status='idle' THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN status='in_use' THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN status='registering' THEN 1 ELSE 0 END),0)
		FROM devices WHERE origin=?`
	args := []any{s.origin}
	if maxUses > 0 {
		query += ` AND uses < ?`
		args = append(args, maxUses)
	}
	var registered, idle, inUse, registering int
	if err := s.db.QueryRow(query, args...).Scan(&registered, &idle, &inUse, &registering); err != nil {
		return Snapshot{}, err
	}
	return Snapshot{Available: registered, Registered: registered, Idle: idle, InUse: inUse, Registering: registering}, nil
}

func (s *deviceStore) retireExhausted(maxUses int) (int, error) {
	if maxUses <= 0 {
		return 0, nil
	}
	result, err := s.db.Exec(`DELETE FROM devices WHERE origin=? AND uses>=?`, s.origin, maxUses)
	if err != nil {
		return 0, err
	}
	count, _ := result.RowsAffected()
	return int(count), nil
}

func (s *deviceStore) claimIdle(ctx context.Context, maxUses int) (deviceState, int, int, bool, error) {
	condition := ""
	args := []any{time.Now().Add(time.Hour).Unix(), time.Now().Unix(), s.origin}
	if maxUses > 0 {
		condition = " AND uses < ?"
		args = append(args, maxUses)
	}
	query := `UPDATE devices SET status='in_use', lease_until=?, updated_at=? WHERE origin=? AND slot=(SELECT slot FROM devices WHERE origin=? AND status='idle'` + condition + ` ORDER BY uses,slot LIMIT 1) RETURNING slot,uses,identifier,adi_pb,model,client_info,user_agent`
	args = append(args[:3], append([]any{s.origin}, args[3:]...)...)
	var slot, uses int
	var identifier, adi []byte
	var profile deviceProfile
	err := s.db.QueryRowContext(ctx, query, args...).Scan(&slot, &uses, &identifier, &adi, &profile.Model, &profile.ClientInfo, &profile.UserAgent)
	if errors.Is(err, sql.ErrNoRows) {
		return deviceState{}, 0, 0, false, nil
	}
	if err != nil {
		return deviceState{}, 0, 0, false, err
	}
	state := deviceState{Identifier: base64.StdEncoding.EncodeToString(identifier), Profile: profile}
	encoded := base64.StdEncoding.EncodeToString(adi)
	state.ADIPB = &encoded
	return state, slot, uses, true, nil
}

func (s *deviceStore) reserveRegistration(ctx context.Context, capacity int, identifier []byte, profile deviceProfile) (int, error) {
	if !profile.valid() {
		return 0, errors.New("invalid local device profile")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var count, slot int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MAX(slot),0)+1 FROM devices WHERE origin=?`, s.origin).Scan(&count, &slot); err != nil {
		return 0, err
	}
	if count >= capacity {
		return 0, errDeviceCapacity
	}
	now := time.Now().Unix()
	if _, err := tx.ExecContext(ctx, `INSERT INTO devices(origin,slot,identifier,adi_pb,model,client_info,user_agent,uses,status,lease_until,created_at,updated_at) VALUES(?,?,?,NULL,?,?,?,0,'registering',0,?,?)`, s.origin, slot, identifier, profile.Model, profile.ClientInfo, profile.UserAgent, now, now); err != nil {
		return 0, err
	}
	return slot, tx.Commit()
}

func (s *deviceStore) finishRegistration(ctx context.Context, slot int, adi []byte) error {
	result, err := s.db.ExecContext(ctx, `UPDATE devices SET adi_pb=?,updated_at=? WHERE origin=? AND slot=? AND status='registering'`, adi, time.Now().Unix(), s.origin, slot)
	if err != nil {
		return err
	}
	if count, _ := result.RowsAffected(); count != 1 {
		return fmt.Errorf("registration row missing")
	}
	return nil
}

func (s *deviceStore) markReady(ctx context.Context, slot int) error {
	result, err := s.db.ExecContext(ctx, `UPDATE devices SET status='in_use',lease_until=?,updated_at=? WHERE origin=? AND slot=? AND status='registering' AND adi_pb IS NOT NULL`, time.Now().Add(time.Hour).Unix(), time.Now().Unix(), s.origin, slot)
	if err != nil {
		return err
	}
	if count, _ := result.RowsAffected(); count != 1 {
		return fmt.Errorf("registration row not ready")
	}
	return nil
}

func (s *deviceStore) failRegistration(slot int) error {
	_, err := s.db.Exec(`DELETE FROM devices WHERE origin=? AND slot=? AND status IN ('registering','in_use')`, s.origin, slot)
	return err
}

func (s *deviceStore) release(slot int) error {
	_, err := s.db.Exec(`UPDATE devices SET status='idle',lease_until=0,updated_at=? WHERE origin=? AND slot=? AND status='in_use'`, time.Now().Unix(), s.origin, slot)
	return err
}

func (s *deviceStore) completeUse(slot, uses, maxUses int, state deviceState) (bool, error) {
	if maxUses > 0 && uses >= maxUses {
		_, err := s.db.Exec(`DELETE FROM devices WHERE origin=? AND slot=?`, s.origin, slot)
		return true, err
	}
	identifier, err := base64.StdEncoding.DecodeString(state.Identifier)
	if err != nil {
		return false, err
	}
	var adi []byte
	if state.ADIPB != nil {
		adi, err = base64.StdEncoding.DecodeString(*state.ADIPB)
		if err != nil {
			return false, err
		}
	}
	_, err = s.db.Exec(`UPDATE devices SET identifier=?,adi_pb=?,model=?,client_info=?,user_agent=?,uses=?,updated_at=? WHERE origin=? AND slot=?`, identifier, adi, state.Profile.Model, state.Profile.ClientInfo, state.Profile.UserAgent, uses, time.Now().Unix(), s.origin, slot)
	return false, err
}

func (s *deviceStore) clear() (int, error) {
	result, err := s.db.Exec(`DELETE FROM devices WHERE origin=?`, s.origin)
	if err != nil {
		return 0, err
	}
	count, _ := result.RowsAffected()
	return int(count), nil
}
