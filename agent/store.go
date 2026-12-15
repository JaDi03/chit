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
	acked_sig  BLOB,
	base       INTEGER NOT NULL DEFAULT 0,
	reclaim_failed_at INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS channels_id ON channels (chain_id, realm, channel_id);
CREATE TABLE IF NOT EXISTS maybe_held (
	key   INTEGER NOT NULL,
	total INTEGER NOT NULL,
	PRIMARY KEY (key, total)
)`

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
	Acked     int64 // highest total the API served
	AckedSig  []byte
	// Base is a receipt the API refused as too low when it was sent again:
	// the next receipt goes on top of it, but closing never pays it.
	Base int64
	// ReclaimFailedAt is when the chain last refused this channel's Reclaim
	// (0 for never): the fee of a failed transaction is still charged.
	ReclaimFailedAt int64
}

// next is the total a new receipt adds its price to.
func (r Row) next() int64 { return max(r.Acked, r.Base) }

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
	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// migrate brings an agent.db written before the base or reclaim_failed_at
// column up to date, in one transaction that a second process opening the
// file waits for. A receipt that file sent with no answer may be held by the
// API, so it is recorded as one the next dearer call can go on top of.
func migrate(db *sql.DB) error {
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	has := func(col string) (bool, error) {
		var n int
		err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('channels') WHERE name = ?`, col).Scan(&n)
		return n == 1, err
	}
	ok, err := has("base")
	if err != nil {
		return err
	}
	if !ok {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE channels ADD COLUMN base INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO maybe_held (key, total)
			SELECT key, signed FROM channels WHERE signed > acked`); err != nil {
			return err
		}
	}
	if ok, err = has("reclaim_failed_at"); err != nil {
		return err
	}
	if !ok {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE channels ADD COLUMN reclaim_failed_at INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Close closes the file.
func (s *Store) Close() error { return s.db.Close() }

const rowColumns = `key, chain_id, realm, splits, coalesce(channel_id, 0), open_tx, seed, deposit, expires_at, opened_at,
	state, signed, signed_sig, acked, acked_sig, base, reclaim_failed_at`

type scanner interface{ Scan(...any) error }

func scanRow(sc scanner) (Row, error) {
	var r Row
	var id int64
	err := sc.Scan(&r.Key, &r.ChainID, &r.Realm, &r.Splits, &id, &r.OpenTx, &r.Seed, &r.Deposit, &r.ExpiresAt,
		&r.OpenedAt, &r.State, &r.Signed, &r.SignedSig, &r.Acked, &r.AckedSig, &r.Base, &r.ReclaimFailedAt)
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
	if _, err := s.db.ExecContext(context.WithoutCancel(ctx), q, args...); err != nil || state != StateReclaimed {
		return err
	}
	// the realm no longer has the channel: no receipt of it can be held
	_, err := s.db.ExecContext(context.WithoutCancel(ctx), `DELETE FROM maybe_held
		WHERE key = ? AND (SELECT state FROM channels WHERE key = ?) = ?`, key, key, StateReclaimed)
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

// dropOpening gives up an opening that is still the one with tx and that
// never reached a block, so no fee was charged: its hash is cleared, and the
// row does not hold a place in MaxChannels. It returns the row as stored.
func (s *Store) dropOpening(ctx context.Context, key int64, tx string) (Row, error) {
	if _, err := s.db.ExecContext(context.WithoutCancel(ctx), `UPDATE channels SET state = ?, open_tx = ''
		WHERE key = ? AND state = ? AND open_tx = ?`, StateFailed, key, StateOpening, tx); err != nil {
		return Row{}, err
	}
	return s.get(ctx, key)
}

// setReclaimFailed records when the chain refused the row's Reclaim.
func (s *Store) setReclaimFailed(ctx context.Context, key, at int64) error {
	_, err := s.db.ExecContext(context.WithoutCancel(ctx), `UPDATE channels SET reclaim_failed_at = ? WHERE key = ?`, at, key)
	return err
}

// errNotOpen means the channel stopped taking receipts meanwhile (chit
// close from another process, for example).
var errNotOpen = errors.New("agent: channel no longer open")

// sign records the receipt total the next request sends: the last one signed
// if it covers price on top of acked and base, else that sum, newly signed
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
	total := r.next() + price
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

// signOn signs base + price on the channel with key, a receipt on top of
// one the API may hold, and keeps it as the signed one if it is the highest.
func (s *Store) signOn(ctx context.Context, key, base, price int64, signFn func(seed []byte, total int64) ([]byte, error)) (int64, []byte, error) {
	ctx = context.WithoutCancel(ctx)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	r, err := scanRow(tx.QueryRowContext(ctx, `SELECT `+rowColumns+` FROM channels WHERE key = ?`, key))
	if err != nil {
		return 0, nil, err
	}
	if r.State != StateOpen {
		return 0, nil, errNotOpen
	}
	total := base + price
	if price > r.Deposit-base {
		return 0, nil, errChannelFull
	}
	sig, err := signFn(r.Seed, total)
	if err != nil {
		return 0, nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE channels SET signed = ?, signed_sig = ? WHERE key = ? AND signed < ?`,
		total, sig, key, total); err != nil {
		return 0, nil, err
	}
	return total, sig, tx.Commit()
}

// maxMaybeHeld bounds the receipts one call tries to pay on top of.
const maxMaybeHeld = 3

// markMaybeHeld records that the API may hold the receipt for total without
// the agent knowing: it was sent with no answer, or refused as too low.
func (s *Store) markMaybeHeld(ctx context.Context, key, total int64) error {
	_, err := s.db.ExecContext(context.WithoutCancel(ctx), `INSERT OR IGNORE INTO maybe_held (key, total)
		SELECT ?, ? WHERE EXISTS (SELECT 1 FROM channels WHERE key = ? AND max(acked, base) < ?)`, key, total, key, total)
	return err
}

// maybeHeld returns, lowest first, the receipts above acked and base and
// below total that the API may hold.
func (s *Store) maybeHeld(ctx context.Context, key, below int64) ([]int64, error) {
	q, err := s.db.QueryContext(context.WithoutCancel(ctx), `SELECT m.total FROM maybe_held m JOIN channels c ON c.key = m.key
		WHERE m.key = ? AND m.total > max(c.acked, c.base) AND m.total < ? ORDER BY m.total LIMIT ?`, key, below, maxMaybeHeld)
	if err != nil {
		return nil, err
	}
	defer func() { _ = q.Close() }()
	var out []int64
	for q.Next() {
		var t int64
		if err := q.Scan(&t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, q.Err()
}

// forgetHeld drops the receipts at or below the one the next receipt goes on
// top of.
func (s *Store) forgetHeld(ctx context.Context, key int64) error {
	_, err := s.db.ExecContext(context.WithoutCancel(ctx), `DELETE FROM maybe_held
		WHERE key = ? AND total <= (SELECT max(acked, base) FROM channels WHERE key = ?)`, key, key)
	return err
}

// ack records that the API served the request paid with total.
func (s *Store) ack(ctx context.Context, key, total int64, sig []byte) error {
	if _, err := s.db.ExecContext(context.WithoutCancel(ctx), `UPDATE channels SET acked = ?, acked_sig = ?
		WHERE key = ? AND acked < ?`, total, sig, key, total); err != nil {
		return err
	}
	return s.forgetHeld(ctx, key)
}

// consume records that the API refused the signed receipt for total, sent
// again with no new money, as too low: the next receipt goes on top of it.
// The API may never have served it, so it is not acked.
func (s *Store) consume(ctx context.Context, key, total int64) error {
	if _, err := s.db.ExecContext(context.WithoutCancel(ctx), `UPDATE channels SET base = signed
		WHERE key = ? AND signed = ? AND max(acked, base) < signed`, key, total); err != nil {
		return err
	}
	return s.forgetHeld(ctx, key)
}

func dbID(id uint64) int64 { return int64(id) } //nolint:gosec // channel IDs count up from 1 and stay far below 2^63
