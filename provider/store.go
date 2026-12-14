package provider

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"math"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
	// registers the "sqlite" driver: pure Go, no cgo
	_ "modernc.org/sqlite"

	"github.com/JaDi03/chit/chain"
)

var (
	// ErrBusy means another paid request on the same channel is still being
	// served; the agent retries after it.
	ErrBusy = errors.New("provider: channel has a request in progress")
	// ErrAboveCapacity means the receipt asks more than the channel holds.
	ErrAboveCapacity = errors.New("provider: receipt total is above the channel capacity")
	// ErrTotalTooLow means the receipt does not add at least the price to
	// what was already paid.
	ErrTotalTooLow = errors.New("provider: receipt total does not cover the price")
	// ErrNoChannel means the store holds nothing for that channel.
	ErrNoChannel = errors.New("provider: channel not in the store")
)

const schema = `
CREATE TABLE IF NOT EXISTS channels (
	id            INTEGER PRIMARY KEY,
	owner         TEXT    NOT NULL,
	pubkey        BLOB    NOT NULL,
	splits        TEXT    NOT NULL,
	capacity      INTEGER NOT NULL,
	settled       INTEGER NOT NULL,
	expires_at    INTEGER NOT NULL,
	closed_at     INTEGER NOT NULL,
	deadline      INTEGER NOT NULL,
	fetched_at    INTEGER NOT NULL,
	confirmed     INTEGER NOT NULL DEFAULT 0,
	confirmed_sig BLOB,
	pending       INTEGER,
	pending_sig   BLOB,
	pending_token TEXT,
	settle_tx     TEXT,
	read_at       INTEGER NOT NULL DEFAULT 0,
	gone          INTEGER NOT NULL DEFAULT 0
)`

// Store keeps, per channel, the chain's view of it and the receipts this
// provider accepted, in one SQLite file. A receipt is pending while its
// request is served and confirmed once the response was below 400; only
// confirmed receipts are settled.
type Store struct {
	db   *sql.DB
	lock *flock.Flock
	path string
}

// ErrStoreInUse means another Store, in this process or another, holds the
// file.
var ErrStoreInUse = errors.New("provider: the store file is open elsewhere; use one Store per file")

// OpenStore opens or creates the SQLite file at path and holds it until
// Close with an operating system lock on "<file>.lock", whatever path names
// the file: a second OpenStore on it, in this process or another, fails with
// ErrStoreInUse, so it can never drop the first one's pending receipts. The
// file must be on a local disk. Writes are synced to disk before they
// return. Pending receipts left by a previous run are discarded: nothing
// says their requests were served.
func OpenStore(path string) (*Store, error) {
	file, err := realPath(path)
	if err != nil {
		return nil, err
	}
	lock := flock.New(file + ".lock")
	held, err := lock.TryLock()
	if err != nil {
		return nil, err
	}
	if !held {
		return nil, ErrStoreInUse
	}
	db, err := openDB(file)
	if err != nil {
		_ = lock.Unlock()
		return nil, err
	}
	return &Store{db: db, lock: lock, path: path}, nil
}

func openDB(path string) (*sql.DB, error) {
	dsn := path + "?_busy_timeout=2000&_journal_mode=WAL&_synchronous=FULL&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// one connection serializes every write of this process
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	for _, q := range []string{
		schema,
		`UPDATE channels SET pending = NULL, pending_sig = NULL, pending_token = NULL WHERE pending IS NOT NULL`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	return db, nil
}

// realPath names the file the one way the system resolves it: absolute,
// with links in its folder followed, so every path to it shares one lock.
// On Windows the lock file is the same for any letter case of the path.
func realPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", err
	}
	full := filepath.Join(dir, filepath.Base(abs))
	if target, err := filepath.EvalSymlinks(full); err == nil {
		full = target
	}
	return full, nil
}

// Close closes the file and lets it go.
func (s *Store) Close() error {
	err := s.db.Close()
	if uerr := s.lock.Unlock(); err == nil {
		err = uerr
	}
	return err
}

// Channel returns the stored chain view of a channel and when it was read.
func (s *Store) Channel(ctx context.Context, id uint64) (chain.Channel, time.Time, error) {
	ctx = context.WithoutCancel(ctx)
	key, ok := dbID(id)
	if !ok {
		return chain.Channel{}, time.Time{}, ErrNoChannel
	}
	ch := chain.Channel{ID: id}
	var fetched int64
	var gone bool
	err := s.db.QueryRowContext(ctx, `SELECT owner, pubkey, splits, capacity, settled, expires_at, closed_at, deadline, fetched_at, gone
		FROM channels WHERE id = ?`, key).Scan(&ch.Owner, &ch.PubKey, &ch.Splits, &ch.Capacity, &ch.Settled,
		&ch.ExpiresAt, &ch.ClosedAt, &ch.Deadline, &fetched, &gone)
	if errors.Is(err, sql.ErrNoRows) {
		return chain.Channel{}, time.Time{}, ErrNoChannel
	}
	if err != nil {
		return chain.Channel{}, time.Time{}, err
	}
	if gone {
		return chain.Channel{}, time.Time{}, ErrChannelGone
	}
	return ch, time.Unix(fetched, 0), nil
}

// SaveChannel stores the chain view of a channel read at fetched, keeping
// the receipts already stored for it.
func (s *Store) SaveChannel(ctx context.Context, ch chain.Channel, fetched time.Time) error {
	ctx = context.WithoutCancel(ctx)
	key, ok := dbID(ch.ID)
	if !ok {
		return ErrNoChannel
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO channels (id, owner, pubkey, splits, capacity, settled, expires_at, closed_at, deadline, fetched_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET owner = excluded.owner, pubkey = excluded.pubkey, splits = excluded.splits,
			capacity = excluded.capacity, settled = excluded.settled, expires_at = excluded.expires_at,
			closed_at = excluded.closed_at, deadline = excluded.deadline, fetched_at = excluded.fetched_at`,
		key, ch.Owner, ch.PubKey, ch.Splits, ch.Capacity, ch.Settled, ch.ExpiresAt, ch.ClosedAt, ch.Deadline, fetched.Unix())
	return err
}

// Reserve records a verified receipt as pending for one request and returns
// the token that Confirm or Release must name. It fails if another request
// on the channel is pending, if the total is above the capacity, or if it
// does not add at least price to the larger of the confirmed and the settled
// totals. The check and the write are one transaction. A pending receipt
// stays until its request ends or the store is reopened.
func (s *Store) Reserve(ctx context.Context, id uint64, cumulative int64, sig []byte, price int64) (string, error) {
	ctx = context.WithoutCancel(ctx)
	key, ok := dbID(id)
	if !ok {
		return "", ErrNoChannel
	}
	token, err := newToken()
	if err != nil {
		return "", err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()

	var capacity, settled, confirmed int64
	var pending sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT capacity, settled, confirmed, pending_token FROM channels WHERE id = ?`, key).
		Scan(&capacity, &settled, &confirmed, &pending)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNoChannel
	}
	if err != nil {
		return "", err
	}
	if pending.Valid {
		return "", ErrBusy
	}
	if cumulative > capacity {
		return "", ErrAboveCapacity
	}
	base := max(confirmed, settled)
	if price > math.MaxInt64-base || cumulative < base+price {
		return "", ErrTotalTooLow
	}
	if _, err := tx.ExecContext(ctx, `UPDATE channels SET pending = ?, pending_sig = ?, pending_token = ? WHERE id = ?`,
		cumulative, sig, token, key); err != nil {
		return "", err
	}
	return token, tx.Commit()
}

// Confirm makes the pending receipt of reservation token the confirmed one:
// its request was served. It reports false if that reservation is gone.
func (s *Store) Confirm(ctx context.Context, id uint64, token string) (bool, error) {
	ctx = context.WithoutCancel(ctx)
	key, _ := dbID(id)
	res, err := s.db.ExecContext(ctx, `UPDATE channels SET confirmed = pending, confirmed_sig = pending_sig,
		pending = NULL, pending_sig = NULL, pending_token = NULL WHERE id = ? AND pending_token = ?`, key, token)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Release drops the pending receipt of reservation token: its request
// failed, so the agent does not pay for it.
func (s *Store) Release(ctx context.Context, id uint64, token string) error {
	ctx = context.WithoutCancel(ctx)
	key, _ := dbID(id)
	_, err := s.db.ExecContext(ctx, `UPDATE channels SET pending = NULL, pending_sig = NULL, pending_token = NULL
		WHERE id = ? AND pending_token = ?`, key, token)
	return err
}

func newToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// Confirmed returns the latest confirmed receipt of a channel.
func (s *Store) Confirmed(ctx context.Context, id uint64) (int64, []byte, error) {
	ctx = context.WithoutCancel(ctx)
	key, ok := dbID(id)
	if !ok {
		return 0, nil, ErrNoChannel
	}
	var cum int64
	var sig []byte
	err := s.db.QueryRowContext(ctx, `SELECT confirmed, confirmed_sig FROM channels WHERE id = ?`, key).Scan(&cum, &sig)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, ErrNoChannel
	}
	return cum, sig, err
}

// Unsettled lists the channels whose confirmed total is above what the chain
// last said was settled, soonest deadline first.
func (s *Store) Unsettled(ctx context.Context) ([]chain.Channel, error) {
	ctx = context.WithoutCancel(ctx)
	rows, err := s.db.QueryContext(ctx, `SELECT id, settled, deadline FROM channels WHERE confirmed > settled AND gone = 0 ORDER BY deadline`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []chain.Channel
	for rows.Next() {
		var key int64
		var ch chain.Channel
		if err := rows.Scan(&key, &ch.Settled, &ch.Deadline); err != nil {
			return nil, err
		}
		ch.ID = uint64(key) //nolint:gosec // ids are stored only through dbID, so key >= 1
		out = append(out, ch)
	}
	return out, rows.Err()
}

// MarkSettled records that the chain settled up to settled with tx.
func (s *Store) MarkSettled(ctx context.Context, id uint64, settled int64, tx string) error {
	ctx = context.WithoutCancel(ctx)
	key, _ := dbID(id)
	_, err := s.db.ExecContext(ctx, `UPDATE channels SET settled = max(settled, ?), settle_tx = ? WHERE id = ?`, settled, tx, key)
	return err
}

// ClaimRead lets one caller read channel id from the chain if no read was
// attempted in the last gap, and records the attempt whatever its result.
// It reports false when another read is too recent.
func (s *Store) ClaimRead(ctx context.Context, id uint64, now time.Time, gap time.Duration) (bool, error) {
	ctx = context.WithoutCancel(ctx)
	key, _ := dbID(id)
	res, err := s.db.ExecContext(ctx, `UPDATE channels SET read_at = ? WHERE id = ? AND read_at <= ?`,
		now.Unix(), key, now.Add(-gap).Unix())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// MarkGone records that channel id can never be paid again (reclaimed, or
// past its settle deadline): it is not read or settled any more.
func (s *Store) MarkGone(ctx context.Context, id uint64) error {
	ctx = context.WithoutCancel(ctx)
	key, _ := dbID(id)
	_, err := s.db.ExecContext(ctx, `UPDATE channels SET gone = 1 WHERE id = ?`, key)
	return err
}

// dbID maps a channel id to SQLite's signed INTEGER. The realm counts ids up
// from 1, so ids above MaxInt64 never occur and are refused.
func dbID(id uint64) (int64, bool) {
	if id == 0 || id > math.MaxInt64 {
		return 0, false
	}
	return int64(id), true
}
