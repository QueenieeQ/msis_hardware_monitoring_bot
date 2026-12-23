package master

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	_ "modernc.org/sqlite"
)

const (
	RoleAgent    = "agent"
	RoleOperator = "operator"
)

type Store struct{ db *sql.DB }

const schema = `
CREATE TABLE IF NOT EXISTS tokens (
  name TEXT PRIMARY KEY, role TEXT NOT NULL, hash TEXT NOT NULL UNIQUE,
  created INTEGER NOT NULL, revoked INTEGER NOT NULL DEFAULT 0, last_seen INTEGER NOT NULL DEFAULT 0, device TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS samples (
  machine TEXT NOT NULL, ts INTEGER NOT NULL, metrics TEXT NOT NULL,
  PRIMARY KEY (machine, ts)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS samples_ts ON samples (ts);
CREATE TABLE IF NOT EXISTS alerts (
  machine TEXT NOT NULL, rule TEXT NOT NULL, since INTEGER NOT NULL,
  notified INTEGER NOT NULL, value REAL NOT NULL, PRIMARY KEY (machine, rule));
CREATE TABLE IF NOT EXISTS outbox (
  id INTEGER PRIMARY KEY AUTOINCREMENT, chat INTEGER NOT NULL, text TEXT NOT NULL);
`

func OpenStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "hwmon.db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	// Databases from before devices could join by themselves lack this column.
	var n int
	err = db.QueryRow(`SELECT count(*) FROM pragma_table_info('tokens') WHERE name='device'`).Scan(&n)
	if err == nil && n == 0 {
		_, err = db.Exec(`ALTER TABLE tokens ADD COLUMN device TEXT NOT NULL DEFAULT ''`)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// insertToken adds a token, or replaces a revoked one of the same name.
const insertToken = `INSERT INTO tokens (name, role, hash, created, device) VALUES (?,?,?,?,?)
	ON CONFLICT(name) DO UPDATE SET role=excluded.role, hash=excluded.hash, created=excluded.created,
	device=excluded.device, revoked=0, last_seen=0 WHERE revoked=1`

func newToken() string {
	raw := make([]byte, 32)
	rand.Read(raw)
	return "hwm_" + hex.EncodeToString(raw)
}

// AddToken creates a token and returns it. Only its hash is stored; tokens
// are 256 random bits, so a plain SHA-256 is enough.
func (s *Store) AddToken(name, role string) (string, error) {
	if !nameRE.MatchString(name) {
		return "", errors.New("a name may use letters, digits, dot, dash and underscore (up to 64)")
	}
	token := newToken()
	res, err := s.db.Exec(insertToken, name, role, hash(token), time.Now().Unix(), "")
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", fmt.Errorf("%s already has a token; revoke it first", name)
	}
	return token, nil
}

func hash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

func (s *Store) Revoke(name string) error {
	res, err := s.db.Exec(`UPDATE tokens SET revoked=1 WHERE name=? AND revoked=0`, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("no active token called %s", name)
	}
	return nil
}

// Authenticate returns the name behind a token, or "" if it is not valid.
func (s *Store) Authenticate(tokenHash, role string) (string, error) {
	var name string
	err := s.db.QueryRow(`SELECT name FROM tokens WHERE hash=? AND role=? AND revoked=0`, tokenHash, role).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return name, err
}

type TokenInfo struct {
	Name, Role string
	LastSeen   time.Time // zero if never
}

func (s *Store) Tokens(role string) ([]TokenInfo, error) {
	rows, err := s.db.Query(`SELECT name, role, last_seen FROM tokens
		WHERE revoked=0 AND (role=?1 OR ?1='') ORDER BY name`, role)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TokenInfo
	for rows.Next() {
		var t TokenInfo
		var ms int64
		if err := rows.Scan(&t.Name, &t.Role, &ms); err != nil {
			return nil, err
		}
		if ms > 0 {
			t.LastSeen = time.UnixMilli(ms)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) Seen(name string, at time.Time) error {
	_, err := s.db.Exec(`UPDATE tokens SET last_seen=? WHERE name=?`, at.UnixMilli(), name)
	return err
}

// AddSample stores one minute of history: {"metric":[average,maximum]}.
func (s *Store) AddSample(machine string, minute time.Time, m map[string][2]float64) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT OR REPLACE INTO samples VALUES (?,?,?)`, machine, minute.Unix(), string(b))
	return err
}

func (s *Store) Prune(before time.Time) error {
	_, err := s.db.Exec(`DELETE FROM samples WHERE ts < ?`, before.Unix())
	return err
}

// SaveEvent records the alert state and queues its messages in one step, so
// neither can be lost without the other.
func (s *Store) SaveEvent(ev Event, chats []int64, text string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if ev.Kind == Resolved {
		_, err = tx.Exec(`DELETE FROM alerts WHERE machine=? AND rule=?`, ev.Machine, ev.Rule.Name)
	} else {
		_, err = tx.Exec(`INSERT OR REPLACE INTO alerts VALUES (?,?,?,?,?)`,
			ev.Machine, ev.Rule.Name, ev.Since.UnixMilli(), ev.At.UnixMilli(), ev.Value)
	}
	if err != nil {
		return err
	}
	for _, c := range chats {
		if _, err := tx.Exec(`INSERT INTO outbox (chat, text) VALUES (?,?)`, c, text); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) DropAlert(key alertKey) error {
	_, err := s.db.Exec(`DELETE FROM alerts WHERE machine=? AND rule=?`, key.Machine, key.Rule)
	return err
}

func (s *Store) DropMachineAlerts(machine string) error {
	_, err := s.db.Exec(`DELETE FROM alerts WHERE machine=?`, machine)
	return err
}

func (s *Store) Alerts() (map[alertKey]alertState, error) {
	rows, err := s.db.Query(`SELECT machine, rule, since, notified, value FROM alerts`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[alertKey]alertState{}
	for rows.Next() {
		var k alertKey
		var st alertState
		var since, notified int64
		if err := rows.Scan(&k.Machine, &k.Rule, &since, &notified, &st.Value); err != nil {
			return nil, err
		}
		st.Since, st.Notified = time.UnixMilli(since), time.UnixMilli(notified)
		out[k] = st
	}
	return out, rows.Err()
}

type outMsg struct {
	ID, Chat int64
	Text     string
}

func (s *Store) Outbox() ([]outMsg, error) {
	rows, err := s.db.Query(`SELECT id, chat, text FROM outbox ORDER BY id LIMIT 50`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []outMsg
	for rows.Next() {
		var m outMsg
		if err := rows.Scan(&m.ID, &m.Chat, &m.Text); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) Sent(id int64) error {
	_, err := s.db.Exec(`DELETE FROM outbox WHERE id=?`, id)
	return err
}
