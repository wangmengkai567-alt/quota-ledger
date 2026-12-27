package ledger

import (
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestMarkReadyConcurrentLockLoss(t *testing.T) {
	t.Parallel()

	for iteration := 0; iteration < 1000; iteration++ {
		store := &Store{lockConn: &pgx.Conn{}, lockLost: make(chan struct{})}
		start := make(chan struct{})
		result := make(chan error, 1)
		var workers sync.WaitGroup
		workers.Add(2)
		go func() {
			defer workers.Done()
			<-start
			result <- store.MarkReady()
		}()
		go func() {
			defer workers.Done()
			<-start
			store.loseInstanceLock()
		}()
		close(start)
		workers.Wait()
		if err := <-result; err == nil && store.Ready() {
			t.Fatalf("iteration %d: MarkReady succeeded and left the store ready after lock loss", iteration)
		}
		if store.Ready() {
			t.Fatalf("iteration %d: store is ready after lock loss", iteration)
		}
	}
}

func TestMarkReadyAfterLockLoss(t *testing.T) {
	t.Parallel()

	store := &Store{lockConn: &pgx.Conn{}, lockLost: make(chan struct{})}
	store.loseInstanceLock()
	if err := store.MarkReady(); err == nil {
		t.Fatal("MarkReady() error = nil after lock loss")
	}
	if store.Ready() {
		t.Fatal("store is ready after lock loss")
	}
}
