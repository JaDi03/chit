package agent

import (
	"context"
	"database/sql"
	"errors"
	"os"

	// registers the "sqlite" driver: pure Go, no cgo
	_ "modernc.org/sqlite"
)

// Channel states. Only an open channel takes new receipts.
const (
	StateOpening   = "opening"   // OpenChannel sent, ID not known yet
	StateOpen      = "open"      // takes receipts
	StateEnded     = "ended"     // closed by its owner, expired or full
	StateClosing   = "closing"   // chit close asked; no more receipts
	StateClosed    = "closed"    // Close landed; reclaim after the deadline
	StateFailed    = "failed"    // OpenChannel failed on chain
	StateReclaimed = "reclaimed" // the realm no longer has it
)

const schema = `
CREATE TABLE IF NOT EXISTS channels (
	key        INTEGER PRIMARY KEY AUTOINCREMENT,
	chain_id   TEXT    NOT NULL,
	realm      TEXT    NOT NULL,
	splits     TEXT    NOT NULL,
	channel_id INTEGER,
	open_tx    TEXT    NOT NULL,
	seed       BLOB    NOT NULL,
	deposit    INTEGER NOT NULL,
	expires_at INTEGER NOT NULL,
	opened_at  INTEGER NOT NULL,
	state      TEXT    NOT NULL,
	signed     INTEGER NOT NULL DEFAULT 0,
	signed_sig BLOB,
	acked      INTEGER NOT NULL DEFAULT 0,
	acked_sig  BLOB
);
CREATE UNIQUE INDEX IF NOT EXISTS channels_id ON channels (chain_id, realm, channel_id)`

// Row is one channel the agent opened, as agent.db keeps it.
type Row struct {
	Key       int64
	ChainID   string
	Realm     string
	Splits    string
	ChannelID uint64 // 0 while opening
	OpenTx    string
	Seed      []byte
	Deposit   int64
	ExpiresAt int64
	OpenedAt  int64
	State     string
	Signed    int64 // highest total signed
	SignedSig []byte
	Acked     int64 // highest total the API served or said it holds
	AckedSig  []byte
}

// ErrNoRow means agent.db has no such channel.
var ErrNoRow = errors.New("agent: channel not in agent.db")

// Store is agent.db: the agent's channels, their receipt keys and the
// receipts it signed. Several processes may open it (the agent and the chit
// command); SQLite serializes their writes.
type Store struct {
	db *sql.DB
}

// OpenStore opens or creates agent.db at path. A new file is created
// readable by its user only on systems with Unix permissions; on Windows it
// keeps the folder's access list, the user profile's by default.
func OpenStore(path string) (*Store, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // the path is the agent's own config
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	db, err := sql.Open("sqlite", path+"?_busy_timeout=5000&_journal_mode=WAL&_synchronous=FULL&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(context.Background(), schema); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// Close closes the file.
func (s *Store) Close() error { return s.db.Close() }

const rowColumns = `key, chain_id, realm, splits, coalesce(channel_id, 0), open_tx, seed, deposit, expires_at, opened_at,
	state, signed, signed_sig, acked, acked_sig`

type scanner interface{ Scan(...any) error }

func scanRow(sc scanner) (Row, error) {
	var r Row
	var id int64
	err := sc.Scan(&r.Key, &r.ChainID, &r.Realm, &r.Splits, &id, &r.OpenTx, &r.Seed, &r.Deposit, &r.ExpiresAt,
		&r.OpenedAt, &r.State, &r.Signed, &r.SignedSig, &r.Acked, &r.AckedSig)
	if errors.Is(err, sql.ErrNoRows) {
		return Row{}, ErrNoRow
	}
	r.ChannelID = uint64(id) //nolint:gosec // stored from a uint64 channel ID
	return r, err
}

// Rows returns every channel of chainID and realm, oldest first.
func (s *Store) Rows(ctx context.Context, chainID, realm string) ([]Row, error) {
	ctx = context.WithoutCancel(ctx)
	q, err := s.db.QueryContext(ctx, `SELECT `+rowColumns+` FROM channels WHERE chain_id = ? AND realm = ? ORDER BY key`, chainID, realm)
	if err != nil {
		return nil, err
	}
	defer func() { _ = q.Close() }()
	var out []Row
	for q.Next() {
		r, err := scanRow(q)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, q.Err()
}

// ByChannel returns the row of channel id.
func (s *Store) ByChannel(ctx context.Context, chainID, realm string, id uint64) (Row, error) {
	ctx = context.WithoutCancel(ctx)
	return scanRow(s.db.QueryRowContext(ctx, `SELECT `+rowColumns+` FROM channels WHERE chain_id = ? AND realm = ? AND channel_id = ?`,
		chainID, realm, dbID(id)))
}

// get returns the row with key.
func (s *Store) get(ctx context.Context, key int64) (Row, error) {
	return scanRow(s.db.QueryRowContext(context.WithoutCancel(ctx), `SELECT `+rowColumns+` FROM channels WHERE key = ?`, key))
}

// addOpening records a channel about to be opened, with its receipt key,
// before the transaction is sent.
func (s *Store) addOpening(ctx context.Context, r Row) (int64, error) {
	res, err := s.db.ExecContext(context.WithoutCancel(ctx), `INSERT INTO channels
		(chain_id, realm, splits, open_tx, seed, deposit, expires_at, opened_at, state) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ChainID, r.Realm, r.Splits, r.OpenTx, r.Seed, r.Deposit, r.ExpiresAt, r.OpenedAt, StateOpening)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// setOpenTx stores the hash of a signed OpenChannel. It fails, and the
// transaction must not be sent, if the row was given up meanwhile.
func (s *Store) setOpenTx(ctx context.Context, key int64, tx string) error {
	res, err := s.db.ExecContext(context.WithoutCancel(ctx), `UPDATE channels SET open_tx = ? WHERE key = ? AND state = ?`,
		tx, key, StateOpening)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.New("agent: the opening was given up before it was sent")
	}
	return nil
}

func (s *Store) setOpened(ctx context.Context, key int64, id uint64) error {
	_, err := s.db.ExecContext(context.WithoutCancel(ctx), `UPDATE channels SET channel_id = ?, state = ? WHERE key = ? AND state = ?`,
		dbID(id), StateOpen, key, StateOpening)
	return err
}

// setState moves a row to state, unless it is already in one of keep.
func (s *Store) setState(ctx context.Context, key int64, state string, keep ...string) error {
	q := `UPDATE channels SET state = ? WHERE key = ?`
	args := []any{state, key}
	for _, k := range keep {
		q += ` AND state != ?`
		args = append(args, k)
	}
	_, err := s.db.ExecContext(context.WithoutCancel(ctx), q, args...)
	return err
}

// failOpening gives up an opening that is still the one with tx ("" for
// none): a hash stored meanwhile means it was sent, and it stays opening.
// It returns the row as stored.
func (s *Store) failOpening(ctx context.Context, key int64, tx string) (Row, error) {
	if _, err := s.db.ExecContext(context.WithoutCancel(ctx), `UPDATE channels SET state = ?
		WHERE key = ? AND state = ? AND open_tx = ?`, StateFailed, key, StateOpening, tx); err != nil {
		return Row{}, err
	}
	return s.get(ctx, key)
}

// errNotOpen means the channel stopped taking receipts meanwhile (chit
// close from another process, for example).
var errNotOpen = errors.New("agent: channel no longer open")

// sign records the receipt total the next request sends: the unanswered one
// if there is one and it covers price, else acked + price, newly signed
// (fresh). sign signs it with the row's key inside the same transaction, so
// two processes never pick different totals for one channel.
func (s *Store) sign(ctx context.Context, key, price int64, signFn func(seed []byte, total int64) ([]byte, error)) (int64, []byte, bool, error) {
	ctx = context.WithoutCancel(ctx)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	r, err := scanRow(tx.QueryRowContext(ctx, `SELECT `+rowColumns+` FROM channels WHERE key = ?`, key))
	if err != nil {
		return 0, nil, false, err
	}
	if r.State != StateOpen {
		return 0, nil, false, errNotOpen
	}
	total := r.Acked + price
	if r.Signed >= total {
		if err := tx.Commit(); err != nil {
			return 0, nil, false, err
		}
		return r.Signed, r.SignedSig, false, nil
	}
	if total > r.Deposit {
		return 0, nil, false, errChannelFull
	}
	sig, err := signFn(r.Seed, total)
	if err != nil {
		return 0, nil, false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE channels SET signed = ?, signed_sig = ? WHERE key = ?`, total, sig, key); err != nil {
		return 0, nil, false, err
	}
	return total, sig, true, tx.Commit()
}

// ack records that the API served the request paid with total.
func (s *Store) ack(ctx context.Context, key, total int64, sig []byte) error {
	_, err := s.db.ExecContext(context.WithoutCancel(ctx), `UPDATE channels SET acked = ?, acked_sig = ?
		WHERE key = ? AND acked < ?`, total, sig, key, total)
	return err
}

// consume records that the API holds the signed receipt for total, sent
// again with no new money, so the next receipt goes on top of it.
func (s *Store) consume(ctx context.Context, key, total int64) error {
	_, err := s.db.ExecContext(context.WithoutCancel(ctx), `UPDATE channels SET acked = signed, acked_sig = signed_sig
		WHERE key = ? AND signed = ? AND acked < signed`, key, total)
	return err
}

func dbID(id uint64) int64 { return int64(id) } //nolint:gosec // channel IDs count up from 1 and stay far below 2^63
