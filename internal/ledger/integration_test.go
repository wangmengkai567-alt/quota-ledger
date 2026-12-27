package ledger

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var integrationSequence atomic.Uint64

func TestPostgreSQLIntegration(t *testing.T) {
	databaseURL := os.Getenv("TALLY_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("set TALLY_TEST_DATABASE_URL to run PostgreSQL integration tests")
	}

	t.Run("concurrent reservations", testConcurrentReservations(databaseURL))
	t.Run("idempotency and retry", testIdempotencyAndRetry(databaseURL))
	t.Run("transaction rollback", testTransactionRollback(databaseURL))
	t.Run("settlement and debt", testSettlementAndDebt(databaseURL))
	t.Run("startup recovery", testStartupRecovery(databaseURL))
	t.Run("late evidence adjustments", testLateEvidenceAdjustments(databaseURL))
	t.Run("recovery evidence race", testRecoveryEvidenceRace(databaseURL))
	t.Run("instance lock", testInstanceLock(databaseURL))
	t.Run("in-flight release and stream ID conflict", testInFlightReleaseAndStreamID(databaseURL))
}

func testInFlightReleaseAndStreamID(databaseURL string) func(*testing.T) {
	return func(t *testing.T) {
		store := openIntegrationStore(t, databaseURL, newIntegrationProject(), 1000)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		params := integrationReserveParams(store, "in-flight-release", 100)
		if _, err := store.Reserve(ctx, params); err != nil {
			t.Fatal(err)
		}
		if err := store.BeginInFlight(ctx, params.RequestID, params.AttemptID, store.BootID()); err != nil {
			t.Fatal(err)
		}
		if err := store.Release(ctx, params.RequestID, params.AttemptID, ClientFailed); err != nil {
			t.Fatalf("Release(IN_FLIGHT) error: %v", err)
		}
		if err := store.Release(ctx, params.RequestID, params.AttemptID, ClientFailed); err != nil {
			t.Fatalf("repeated Release error: %v", err)
		}
		if err := store.Settle(ctx, params.RequestID, params.AttemptID, Usage{InputTokens: 1, OutputTokens: 2, TotalTokens: 3}); !errors.Is(err, ErrInvalidTransition) {
			t.Fatalf("Settle after Release error = %v, want ErrInvalidTransition", err)
		}
		if err := store.MarkUncertain(ctx, params.RequestID, params.AttemptID, ClientIncomplete, time.Now().Add(time.Hour)); !errors.Is(err, ErrInvalidTransition) {
			t.Fatalf("MarkUncertain after Release error = %v, want ErrInvalidTransition", err)
		}
		assertAttemptStatus(t, ctx, store, params.RequestID, StatusReleased)
		assertQuota(t, ctx, store, Quota{BudgetTokens: 1000, FrozenTokens: 0, ChargedTokens: 0, NetTokens: 1000, AvailableTokens: 1000})

		if err := store.RecordProviderStreamID(ctx, params.AttemptID, "stream-1"); err != nil {
			t.Fatal(err)
		}
		if err := store.RecordProviderStreamID(ctx, params.AttemptID, "stream-1"); err != nil {
			t.Fatal(err)
		}
		if err := store.RecordProviderStreamID(ctx, params.AttemptID, "stream-2"); !errors.Is(err, ErrEvidenceConflict) {
			t.Fatalf("conflicting stream ID error = %v, want ErrEvidenceConflict", err)
		}
		assertLedgerInvariant(t, ctx, store)
	}
}

func testConcurrentReservations(databaseURL string) func(*testing.T) {
	return func(t *testing.T) {
		store := openIntegrationStore(t, databaseURL, newIntegrationProject(), 10000)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		type result struct {
			admission Admission
			err       error
		}
		start := make(chan struct{})
		results := make(chan result, 100)
		var workers sync.WaitGroup
		for index := 0; index < 100; index++ {
			workers.Add(1)
			go func() {
				defer workers.Done()
				<-start
				params := integrationReserveParams(store, fmt.Sprintf("concurrent-%d", index), 1000)
				admission, err := store.Reserve(ctx, params)
				results <- result{admission: admission, err: err}
			}()
		}
		close(start)
		workers.Wait()
		close(results)

		admitted := 0
		rejected := 0
		for result := range results {
			switch {
			case result.err == nil:
				admitted++
				if result.admission.Existing || result.admission.Status != StatusReserved {
					t.Fatalf("unexpected admission: %+v", result.admission)
				}
			case errors.Is(result.err, ErrInsufficientFunds):
				rejected++
			default:
				t.Fatalf("Reserve() error = %v", result.err)
			}
		}
		if admitted != 10 || rejected != 90 {
			t.Fatalf("admitted, rejected = %d, %d; want 10, 90", admitted, rejected)
		}
		assertQuota(t, ctx, store, Quota{BudgetTokens: 10000, FrozenTokens: 10000, AvailableTokens: 0})
		assertLedgerInvariant(t, ctx, store)
	}
}

func testIdempotencyAndRetry(databaseURL string) func(*testing.T) {
	return func(t *testing.T) {
		store := openIntegrationStore(t, databaseURL, newIntegrationProject(), 999)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		key := "shared-key"
		type result struct {
			admission Admission
			err       error
		}
		results := make(chan result, 20)
		var workers sync.WaitGroup
		for index := 0; index < 20; index++ {
			workers.Add(1)
			go func() {
				defer workers.Done()
				params := integrationReserveParams(store, fmt.Sprintf("idempotent-%d", index), 400)
				params.IdempotencyKey = &key
				params.RequestDigest = "same-request"
				admission, err := store.Reserve(ctx, params)
				results <- result{admission: admission, err: err}
			}()
		}
		workers.Wait()
		close(results)

		var original Admission
		newAdmissions := 0
		duplicates := 0
		for result := range results {
			if result.err != nil {
				t.Fatalf("Reserve() error = %v", result.err)
			}
			if !result.admission.Existing {
				newAdmissions++
				original = result.admission
			} else {
				duplicates++
			}
		}
		if newAdmissions != 1 || duplicates != 19 {
			t.Fatalf("new, duplicate = %d, %d; want 1, 19", newAdmissions, duplicates)
		}
		assertQuota(t, ctx, store, Quota{BudgetTokens: 999, FrozenTokens: 400, ChargedTokens: 0, NetTokens: 599, AvailableTokens: 599})

		conflictParams := integrationReserveParams(store, "conflict", 1)
		conflictParams.IdempotencyKey = &key
		conflictParams.RequestDigest = "different-request"
		conflict, err := store.Reserve(ctx, conflictParams)
		if !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("conflicting Reserve() error = %v", err)
		}
		if conflict.RequestID != original.RequestID || conflict.AttemptID != original.AttemptID {
			t.Fatalf("conflict admission = %+v, original = %+v", conflict, original)
		}

		retryKey := "retry-after-funds"
		retryParams := integrationReserveParams(store, "retry-after-funds", 600)
		retryParams.IdempotencyKey = &retryKey
		if _, err := store.Reserve(ctx, retryParams); !errors.Is(err, ErrInsufficientFunds) {
			t.Fatalf("underfunded Reserve() error = %v", err)
		}
		if _, err := store.pool.Exec(ctx, "UPDATE project_quota SET budget_tokens = 1000 WHERE project_id = $1", store.projectID); err != nil {
			t.Fatalf("increase budget: %v", err)
		}
		retried, err := store.Reserve(ctx, retryParams)
		if err != nil || retried.Existing {
			t.Fatalf("retry Reserve() = %+v, %v", retried, err)
		}
		assertQuota(t, ctx, store, Quota{BudgetTokens: 1000, FrozenTokens: 1000})
		assertLedgerInvariant(t, ctx, store)
	}
}

func testTransactionRollback(databaseURL string) func(*testing.T) {
	return func(t *testing.T) {
		store := openIntegrationStore(t, databaseURL, newIntegrationProject(), 1000)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		if _, err := store.Reserve(ctx, integrationReserveParams(store, "duplicate-request", 100)); err != nil {
			t.Fatalf("first Reserve() error: %v", err)
		}
		second := integrationReserveParams(store, "duplicate-request", 200)
		second.AttemptID = "different-attempt"
		if _, err := store.Reserve(ctx, second); err == nil {
			t.Fatal("duplicate request ID was accepted")
		}
		assertQuota(t, ctx, store, Quota{BudgetTokens: 1000, FrozenTokens: 100, NetTokens: 900, AvailableTokens: 900})
		assertLedgerInvariant(t, ctx, store)
	}
}

func testSettlementAndDebt(databaseURL string) func(*testing.T) {
	return func(t *testing.T) {
		store := openIntegrationStore(t, databaseURL, newIntegrationProject(), 10)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		params := integrationReserveParams(store, "settled", 8)
		if _, err := store.Reserve(ctx, params); err != nil {
			t.Fatalf("Reserve() error: %v", err)
		}
		if err := store.BeginInFlight(ctx, params.RequestID, params.AttemptID, store.BootID()); err != nil {
			t.Fatalf("BeginInFlight() error: %v", err)
		}
		usage := Usage{InputTokens: 12, OutputTokens: 9, TotalTokens: 21}
		if err := store.Settle(ctx, params.RequestID, params.AttemptID, usage); err != nil {
			t.Fatalf("Settle() error: %v", err)
		}
		if err := store.Settle(ctx, params.RequestID, params.AttemptID, usage); err != nil {
			t.Fatalf("duplicate Settle() error: %v", err)
		}
		conflicting := usage
		conflicting.OutputTokens++
		conflicting.TotalTokens++
		if err := store.Settle(ctx, params.RequestID, params.AttemptID, conflicting); !errors.Is(err, ErrUsageConflict) {
			t.Fatalf("conflicting Settle() error = %v", err)
		}
		if _, err := store.Reconcile(ctx, params.RequestID, integrationEvidence(params, conflicting)); !errors.Is(err, ErrUsageConflict) {
			t.Fatalf("conflicting Reconcile() error = %v", err)
		}
		assertQuota(t, ctx, store, Quota{BudgetTokens: 10, ChargedTokens: 21, NetTokens: -11, DebtTokens: 11})
		view, err := store.Get(ctx, params.RequestID)
		if err != nil {
			t.Fatalf("Get() error: %v", err)
		}
		if view.Status != StatusSettled || view.Usage == nil || *view.Usage != usage || view.ChargedTokens != 21 || len(view.Ledger) != 3 {
			t.Fatalf("settled view = %+v", view)
		}
		assertLedgerInvariant(t, ctx, store)
	}
}

func testStartupRecovery(databaseURL string) func(*testing.T) {
	return func(t *testing.T) {
		projectID := newIntegrationProject()
		first := openIntegrationStore(t, databaseURL, projectID, 1000)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		reserved := integrationReserveParams(first, "recover-reserved", 100)
		inFlight := integrationReserveParams(first, "recover-in-flight", 200)
		uncertain := integrationReserveParams(first, "recover-uncertain", 300)
		settled := integrationReserveParams(first, "recover-settled", 400)
		for _, params := range []ReserveParams{reserved, inFlight, uncertain, settled} {
			if _, err := first.Reserve(ctx, params); err != nil {
				t.Fatalf("Reserve(%s) error: %v", params.RequestID, err)
			}
		}
		for _, params := range []ReserveParams{inFlight, uncertain, settled} {
			if err := first.BeginInFlight(ctx, params.RequestID, params.AttemptID, first.BootID()); err != nil {
				t.Fatalf("BeginInFlight(%s) error: %v", params.RequestID, err)
			}
		}
		if err := first.MarkUncertain(ctx, uncertain.RequestID, uncertain.AttemptID, ClientDisconnected, time.Now().Add(-time.Minute)); err != nil {
			t.Fatalf("MarkUncertain() error: %v", err)
		}
		if err := first.Settle(ctx, settled.RequestID, settled.AttemptID, Usage{InputTokens: 12, OutputTokens: 9, TotalTokens: 21}); err != nil {
			t.Fatalf("Settle() error: %v", err)
		}
		first.Close()

		second := openIntegrationStore(t, databaseURL, projectID, 1000)
		if err := second.RecoverStartup(ctx, time.Hour, 0); err != nil {
			t.Fatalf("RecoverStartup() error: %v", err)
		}
		assertAttemptStatus(t, ctx, second, reserved.RequestID, StatusReleased)
		assertAttemptStatus(t, ctx, second, inFlight.RequestID, StatusUncertain)
		assertAttemptStatus(t, ctx, second, uncertain.RequestID, StatusConservative)
		assertAttemptStatus(t, ctx, second, settled.RequestID, StatusSettled)
		assertQuota(t, ctx, second, Quota{BudgetTokens: 1000, FrozenTokens: 200, ChargedTokens: 321, NetTokens: 479, AvailableTokens: 479})

		before, err := second.Get(ctx, inFlight.RequestID)
		if err != nil || before.ReconcileDeadline == nil {
			t.Fatalf("Get(in-flight) = %+v, %v", before, err)
		}
		if err := second.RecoverStartup(ctx, time.Hour, 0); err != nil {
			t.Fatalf("repeated RecoverStartup() error: %v", err)
		}
		after, err := second.Get(ctx, inFlight.RequestID)
		if err != nil || after.ReconcileDeadline == nil || !after.ReconcileDeadline.Equal(*before.ReconcileDeadline) {
			t.Fatalf("reconcile deadline changed: before %v, after %v, error %v", before.ReconcileDeadline, after.ReconcileDeadline, err)
		}
		assertQuota(t, ctx, second, Quota{BudgetTokens: 1000, FrozenTokens: 200, ChargedTokens: 321, NetTokens: 479, AvailableTokens: 479})

		if _, err := second.pool.Exec(ctx, "UPDATE request_attempt SET reconcile_deadline = now() - interval '1 second' WHERE attempt_id = $1", inFlight.AttemptID); err != nil {
			t.Fatalf("expire reconciliation deadline: %v", err)
		}
		if err := second.RecoverDue(ctx, time.Hour, 0); err != nil {
			t.Fatalf("RecoverDue() error: %v", err)
		}
		assertAttemptStatus(t, ctx, second, inFlight.RequestID, StatusConservative)
		assertQuota(t, ctx, second, Quota{BudgetTokens: 1000, ChargedTokens: 521, NetTokens: 479, AvailableTokens: 479})
		assertLedgerInvariant(t, ctx, second)
	}
}

func testLateEvidenceAdjustments(databaseURL string) func(*testing.T) {
	return func(t *testing.T) {
		tests := []struct {
			name           string
			usage          Usage
			wantAdjustment int64
		}{
			{name: "refund", usage: Usage{InputTokens: 93, OutputTokens: 75, TotalTokens: 168}, wantAdjustment: -232},
			{name: "equal", usage: Usage{InputTokens: 200, OutputTokens: 200, TotalTokens: 400}, wantAdjustment: 0},
			{name: "additional charge", usage: Usage{InputTokens: 250, OutputTokens: 250, TotalTokens: 500}, wantAdjustment: 100},
		}
		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				store := openIntegrationStore(t, databaseURL, newIntegrationProject(), 1000)
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()

				params := integrationReserveParams(store, "late-evidence-"+test.name, 400)
				if _, err := store.Reserve(ctx, params); err != nil {
					t.Fatalf("Reserve() error: %v", err)
				}
				if err := store.BeginInFlight(ctx, params.RequestID, params.AttemptID, store.BootID()); err != nil {
					t.Fatalf("BeginInFlight() error: %v", err)
				}
				if err := store.MarkUncertain(ctx, params.RequestID, params.AttemptID, ClientDisconnected, time.Now().Add(time.Hour)); err != nil {
					t.Fatalf("MarkUncertain() error: %v", err)
				}
				if err := store.ConservativeSettle(ctx, params.RequestID, params.AttemptID); err != nil {
					t.Fatalf("ConservativeSettle() error: %v", err)
				}
				assertQuota(t, ctx, store, Quota{BudgetTokens: 1000, ChargedTokens: 400, NetTokens: 600, AvailableTokens: 600})

				evidence := integrationEvidence(params, test.usage)
				result, err := store.Reconcile(ctx, params.RequestID, evidence)
				if err != nil {
					t.Fatalf("Reconcile() error: %v", err)
				}
				if result.Status != StatusSettled || result.ChargedTokens != test.usage.TotalTokens || result.AdjustmentTokens != test.wantAdjustment || result.Duplicate {
					t.Fatalf("Reconcile() = %+v", result)
				}
				assertQuota(t, ctx, store, Quota{BudgetTokens: 1000, ChargedTokens: test.usage.TotalTokens, NetTokens: 1000 - test.usage.TotalTokens, AvailableTokens: 1000 - test.usage.TotalTokens})

				duplicate, err := store.Reconcile(ctx, params.RequestID, evidence)
				if err != nil || !duplicate.Duplicate || duplicate.AdjustmentTokens != 0 {
					t.Fatalf("duplicate Reconcile() = %+v, %v", duplicate, err)
				}
				conflictingEvidence := evidence
				conflictingEvidence.InputTokens++
				conflictingEvidence.TotalTokens++
				if _, err := store.Reconcile(ctx, params.RequestID, conflictingEvidence); !errors.Is(err, ErrEvidenceConflict) {
					t.Fatalf("conflicting evidence error = %v", err)
				}
				conflictingUsage := evidence
				conflictingUsage.ProviderRequestID = "different-upstream-request"
				conflictingUsage.InputTokens++
				conflictingUsage.TotalTokens++
				if _, err := store.Reconcile(ctx, params.RequestID, conflictingUsage); !errors.Is(err, ErrEvidenceConflict) {
					t.Fatalf("conflicting provider request ID error = %v", err)
				}
				view, err := store.Get(ctx, params.RequestID)
				if err != nil || view.Usage == nil || *view.Usage != test.usage {
					t.Fatalf("adjusted view = %+v, %v", view, err)
				}
				assertLedgerInvariant(t, ctx, store)
			})
		}
	}
}

func testRecoveryEvidenceRace(databaseURL string) func(*testing.T) {
	return func(t *testing.T) {
		store := openIntegrationStore(t, databaseURL, newIntegrationProject(), 1000)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		params := integrationReserveParams(store, "race", 400)
		if _, err := store.Reserve(ctx, params); err != nil {
			t.Fatalf("Reserve() error: %v", err)
		}
		if err := store.BeginInFlight(ctx, params.RequestID, params.AttemptID, store.BootID()); err != nil {
			t.Fatalf("BeginInFlight() error: %v", err)
		}
		if err := store.MarkUncertain(ctx, params.RequestID, params.AttemptID, ClientDisconnected, time.Now().Add(-time.Second)); err != nil {
			t.Fatalf("MarkUncertain() error: %v", err)
		}

		evidence := integrationEvidence(params, Usage{InputTokens: 93, OutputTokens: 75, TotalTokens: 168})
		start := make(chan struct{})
		errorsCh := make(chan error, 2)
		go func() {
			<-start
			err := store.ConservativeSettle(ctx, params.RequestID, params.AttemptID)
			if errors.Is(err, ErrInvalidTransition) {
				err = nil
			}
			errorsCh <- err
		}()
		go func() {
			<-start
			_, err := store.Reconcile(ctx, params.RequestID, evidence)
			errorsCh <- err
		}()
		close(start)
		for index := 0; index < 2; index++ {
			if err := <-errorsCh; err != nil {
				t.Fatalf("concurrent close error: %v", err)
			}
		}

		var workers sync.WaitGroup
		duplicateErrors := make(chan error, 8)
		for index := 0; index < 8; index++ {
			workers.Add(1)
			go func() {
				defer workers.Done()
				result, err := store.Reconcile(ctx, params.RequestID, evidence)
				if err == nil && (!result.Duplicate || result.AdjustmentTokens != 0) {
					err = fmt.Errorf("unexpected duplicate result: %+v", result)
				}
				duplicateErrors <- err
			}()
		}
		workers.Wait()
		close(duplicateErrors)
		for err := range duplicateErrors {
			if err != nil {
				t.Fatalf("duplicate Reconcile() error: %v", err)
			}
		}
		assertAttemptStatus(t, ctx, store, params.RequestID, StatusSettled)
		assertQuota(t, ctx, store, Quota{BudgetTokens: 1000, ChargedTokens: 168, NetTokens: 832, AvailableTokens: 832})
		var closeEvents int
		if err := store.pool.QueryRow(ctx, "SELECT count(*) FROM quota_ledger WHERE attempt_id = $1 AND event_type IN ('RELEASED', 'SETTLED_DIRECT', 'CONSERVATIVE_SETTLED')", params.AttemptID).Scan(&closeEvents); err != nil {
			t.Fatalf("count close events: %v", err)
		}
		if closeEvents != 1 {
			t.Fatalf("close events = %d, want 1", closeEvents)
		}
		assertLedgerInvariant(t, ctx, store)
	}
}

func testInstanceLock(databaseURL string) func(*testing.T) {
	return func(t *testing.T) {
		first := openIntegrationStore(t, databaseURL, newIntegrationProject(), 100)
		second, err := Open(context.Background(), databaseURL, newIntegrationProject(), 100)
		if err != nil {
			t.Fatalf("Open(second) error: %v", err)
		}
		t.Cleanup(second.Close)

		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		_, err = second.AcquireInstanceLock(ctx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("contended AcquireInstanceLock() error = %v, want deadline exceeded", err)
		}
		first.Close()

		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		secondBoot, err := second.AcquireInstanceLock(ctx)
		cancel()
		if err != nil {
			t.Fatalf("AcquireInstanceLock() after release error: %v", err)
		}
		if secondBoot == "" || secondBoot == first.BootID() {
			t.Fatalf("second boot ID = %q, first = %q", secondBoot, first.BootID())
		}
		if err := second.MarkReady(); err != nil {
			t.Fatalf("MarkReady() error: %v", err)
		}
		if err := second.closeInstanceLock(context.Background()); err != nil {
			t.Fatalf("close lock connection: %v", err)
		}
		select {
		case <-second.LockLost():
		case <-time.After(4 * time.Second):
			t.Fatal("lock loss was not reported")
		}
		if second.Ready() {
			t.Fatal("store remains ready after lock loss")
		}
	}
}

func openIntegrationStore(t *testing.T, databaseURL, projectID string, budget int64) *Store {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	store, err := Open(ctx, databaseURL, projectID, budget)
	if err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	t.Cleanup(store.Close)
	bootID, err := store.AcquireInstanceLock(ctx)
	if err != nil {
		t.Fatalf("AcquireInstanceLock() error: %v", err)
	}
	if bootID == "" {
		t.Fatal("AcquireInstanceLock() returned an empty boot ID")
	}
	if err := store.MarkReady(); err != nil {
		t.Fatalf("MarkReady() error: %v", err)
	}
	return store
}

func newIntegrationProject() string {
	return fmt.Sprintf("p5-%d-%d", time.Now().UnixNano(), integrationSequence.Add(1))
}

func integrationReserveParams(store *Store, requestID string, reserved int64) ReserveParams {
	requestID = store.projectID + "-" + requestID
	return ReserveParams{
		RequestID: requestID, AttemptID: requestID + "-attempt", BootID: store.BootID(),
		RequestDigest: "digest-" + requestID, Provider: "mock", ProviderAccountScope: "mock-local-default",
		Model: "mock-qwen", RequestDeadline: time.Now().Add(time.Hour), MeteringVersion: "integration-v1",
		InputContentTokens: reserved, ReservedTokens: reserved,
	}
}

func integrationEvidence(params ReserveParams, usage Usage) Evidence {
	return Evidence{
		AttemptID: params.AttemptID, Provider: params.Provider, ProviderAccountScope: params.ProviderAccountScope,
		Model: params.Model, ProviderRequestID: "upstream-" + params.RequestID, Source: "provider_audit",
		RecordedAt: time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC), Usage: usage,
	}
}

func assertAttemptStatus(t *testing.T, ctx context.Context, store *Store, requestID, want string) {
	t.Helper()
	view, err := store.Get(ctx, requestID)
	if err != nil {
		t.Fatalf("Get(%s) error: %v", requestID, err)
	}
	if view.Status != want {
		t.Fatalf("status for %s = %s, want %s", requestID, view.Status, want)
	}
}

func assertQuota(t *testing.T, ctx context.Context, store *Store, want Quota) {
	t.Helper()
	got, err := store.GetQuota(ctx)
	if err != nil {
		t.Fatalf("GetQuota() error: %v", err)
	}
	if got != want {
		t.Fatalf("quota = %+v, want %+v", got, want)
	}
	if got.BudgetTokens+got.DebtTokens != got.AvailableTokens+got.FrozenTokens+got.ChargedTokens {
		t.Fatalf("quota identity does not hold: %+v", got)
	}
}

func assertLedgerInvariant(t *testing.T, ctx context.Context, store *Store) {
	t.Helper()
	var frozen, charged int64
	err := store.pool.QueryRow(ctx, `
		SELECT COALESCE(sum(l.frozen_delta), 0)::bigint, COALESCE(sum(l.charged_delta), 0)::bigint
		FROM quota_ledger l
		JOIN request_attempt a ON a.attempt_id = l.attempt_id
		JOIN llm_request r ON r.request_id = a.request_id
		WHERE r.project_id = $1`, store.projectID).Scan(&frozen, &charged)
	if err != nil {
		t.Fatalf("sum ledger events: %v", err)
	}
	quota, err := store.GetQuota(ctx)
	if err != nil {
		t.Fatalf("GetQuota() error: %v", err)
	}
	if quota.FrozenTokens != frozen || quota.ChargedTokens != charged {
		t.Fatalf("quota/ledger mismatch: quota %+v, ledger frozen %d charged %d", quota, frozen, charged)
	}
	if quota.BudgetTokens+quota.DebtTokens != quota.AvailableTokens+quota.FrozenTokens+quota.ChargedTokens {
		t.Fatalf("quota identity does not hold: %+v", quota)
	}
}
