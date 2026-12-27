package ledger

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

const instanceLockKey int64 = 7818749353071915647

func (s *Store) AcquireInstanceLock(ctx context.Context) (string, error) {
	if s.lockConn != nil {
		return "", errors.New("instance lock is already held")
	}
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return "", fmt.Errorf("acquire instance lock connection: %w", err)
	}
	raw := conn.Hijack()
	defer func() {
		if s.lockConn == nil {
			_ = raw.Close(context.Background())
		}
	}()
	for {
		var acquired bool
		if err := raw.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", instanceLockKey).Scan(&acquired); err != nil {
			return "", fmt.Errorf("acquire PostgreSQL instance lock: %w", err)
		}
		if acquired {
			break
		}
		timer := time.NewTimer(250 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}
	s.lockConn = raw
	s.bootID = newBootID()
	go s.watchInstanceLock(raw)
	return s.bootID, nil
}

func (s *Store) watchInstanceLock(conn *pgx.Conn) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for range ticker.C {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		s.lockMu.Lock()
		err := conn.Ping(ctx)
		closed := conn.IsClosed()
		s.lockMu.Unlock()
		cancel()
		if s.closing.Load() {
			return
		}
		if err != nil || closed {
			s.loseInstanceLock()
			return
		}
	}
}

func (s *Store) MarkReady() error {
	s.lockMu.Lock()
	defer s.lockMu.Unlock()
	if s.lockConn == nil || s.closing.Load() {
		return errors.New("instance lock is not held")
	}
	select {
	case <-s.lockLost:
		return errors.New("instance lock was lost")
	default:
	}
	s.ready.Store(true)
	return nil
}

func (s *Store) loseInstanceLock() {
	s.lockMu.Lock()
	defer s.lockMu.Unlock()
	s.ready.Store(false)
	close(s.lockLost)
}

func (s *Store) StopAdmission() {
	s.ready.Store(false)
}

func (s *Store) Ready() bool {
	return s.ready.Load()
}

func (s *Store) LockLost() <-chan struct{} {
	return s.lockLost
}

func (s *Store) BootID() string {
	return s.bootID
}

func (s *Store) Close() {
	s.lockMu.Lock()
	s.closing.Store(true)
	s.ready.Store(false)
	s.lockMu.Unlock()
	if s.lockConn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = s.closeInstanceLock(ctx)
		cancel()
	}
	s.pool.Close()
}

func (s *Store) closeInstanceLock(ctx context.Context) error {
	s.lockMu.Lock()
	defer s.lockMu.Unlock()
	if s.lockConn == nil {
		return nil
	}
	return s.lockConn.Close(ctx)
}

func newBootID() string {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		panic(err)
	}
	value[6] = value[6]&0x0f | 0x40
	value[8] = value[8]&0x3f | 0x80
	encoded := hex.EncodeToString(value[:])
	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:32]
}
