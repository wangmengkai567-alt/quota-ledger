package ledger

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestRequestQueryIntegration(t *testing.T) {
	databaseURL := os.Getenv("TALLY_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("set TALLY_TEST_DATABASE_URL to run PostgreSQL integration tests")
	}
	store := openIntegrationStore(t, databaseURL, newIntegrationProject(), 10000)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if store.ProjectID() == "" {
		t.Fatal("ProjectID() is empty")
	}

	reserve := func(suffix, model string, tokens int64, key *string) ReserveParams {
		params := integrationReserveParams(store, suffix, tokens)
		params.Model = model
		params.IdempotencyKey = key
		if _, err := store.Reserve(ctx, params); err != nil {
			t.Fatalf("Reserve(%s) error: %v", suffix, err)
		}
		return params
	}

	key := "ik-" + store.ProjectID()
	p1 := reserve("q1", "mock-qwen", 100, &key)
	if err := store.Release(ctx, p1.RequestID, p1.AttemptID, ClientFailed); err != nil {
		t.Fatal(err)
	}
	p2 := reserve("q2", "mock-qwen", 200, nil)
	if err := store.BeginInFlight(ctx, p2.RequestID, p2.AttemptID, store.BootID()); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkUncertain(ctx, p2.RequestID, p2.AttemptID, ClientDisconnected, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	p3 := reserve("q3", "deepseek-flash", 300, nil)
	if err := store.BeginInFlight(ctx, p3.RequestID, p3.AttemptID, store.BootID()); err != nil {
		t.Fatal(err)
	}
	if err := store.Settle(ctx, p3.RequestID, p3.AttemptID, Usage{InputTokens: 30, OutputTokens: 20, TotalTokens: 50}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetClientResult(ctx, p3.RequestID, ClientCompleted); err != nil {
		t.Fatal(err)
	}

	all, err := store.ListRequests(ctx, RequestFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if all.Total != 3 || len(all.Items) != 3 || all.Limit != DefaultRequestPageSize {
		t.Fatalf("ListRequests(all) = total %d, len %d, limit %d", all.Total, len(all.Items), all.Limit)
	}

	byStatus, err := store.ListRequests(ctx, RequestFilter{Status: StatusUncertain})
	if err != nil {
		t.Fatal(err)
	}
	if byStatus.Total != 1 || byStatus.Items[0].RequestID != p2.RequestID || byStatus.Items[0].ClientResult != ClientDisconnected {
		t.Fatalf("ListRequests(UNCERTAIN) = %+v", byStatus)
	}
	if byStatus.Items[0].ReconcileDeadline == nil {
		t.Fatal("UNCERTAIN item missing reconcile_deadline")
	}

	byModel, err := store.ListRequests(ctx, RequestFilter{Model: "deepseek-flash"})
	if err != nil {
		t.Fatal(err)
	}
	if byModel.Total != 1 || byModel.Items[0].ActualTokens == nil || *byModel.Items[0].ActualTokens != 50 {
		t.Fatalf("ListRequests(model) = %+v", byModel)
	}

	bySearch, err := store.ListRequests(ctx, RequestFilter{Search: key})
	if err != nil {
		t.Fatal(err)
	}
	if bySearch.Total != 1 || bySearch.Items[0].RequestID != p1.RequestID {
		t.Fatalf("ListRequests(search idempotency key) = %+v", bySearch)
	}
	if bySearch.Items[0].IdempotencyKey == nil || *bySearch.Items[0].IdempotencyKey != key {
		t.Fatalf("IdempotencyKey not returned: %+v", bySearch.Items[0])
	}

	page1, err := store.ListRequests(ctx, RequestFilter{Limit: 2, Offset: 0})
	if err != nil {
		t.Fatal(err)
	}
	page2, err := store.ListRequests(ctx, RequestFilter{Limit: 2, Offset: 2})
	if err != nil {
		t.Fatal(err)
	}
	clamped, err := store.ListRequests(ctx, RequestFilter{Limit: 9999, Offset: -5})
	if err != nil {
		t.Fatal(err)
	}
	if page1.Total != 3 || len(page1.Items) != 2 || page2.Total != 3 || len(page2.Items) != 1 {
		t.Fatalf("pagination mismatch: page1=%d page2=%d", len(page1.Items), len(page2.Items))
	}
	if clamped.Limit != MaxRequestPageSize || clamped.Offset != 0 {
		t.Fatalf("limit/offset clamp failed: limit=%d offset=%d", clamped.Limit, clamped.Offset)
	}
	if page1.Items[0].RequestID == page2.Items[0].RequestID {
		t.Fatal("pages overlap")
	}

	counts, err := store.StatusCounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if counts[StatusReleased] != 1 || counts[StatusUncertain] != 1 || counts[StatusSettled] != 1 {
		t.Fatalf("StatusCounts = %v", counts)
	}

	events, err := store.RecentEvents(ctx, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 5 {
		t.Fatalf("RecentEvents len = %d, want 5", len(events))
	}
	if events[0].RequestID != p3.RequestID || events[0].EventType != "SETTLED_DIRECT" {
		t.Fatalf("RecentEvents[0] = %+v, want latest SETTLED_DIRECT", events[0])
	}
}
