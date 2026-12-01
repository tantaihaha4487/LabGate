package core

import (
	"context"
	"database/sql"
	"labgate/internal/store"
	"testing"
	"time"
)

func TestWebhookAnomalySummaryRetainsOneRecentObservation(t *testing.T) {
	s := fixture(t)
	machineID, _ := seed(t, s)
	start := s.Now()
	for _, at := range []time.Time{start, start.Add(time.Second), start.Add(webhookAnomalyInterval)} {
		ctx := context.Background()
		if err := s.Store.Tx(ctx, func(tx *sql.Tx) error {
			return summarizeWebhookAnomaly(ctx, tx, machineID, "session_close", "Unrecognized terminal generation reported.", store.Time(at))
		}); err != nil {
			t.Fatal(err)
		}
		var count int
		var last int64
		if err := s.Store.DB.QueryRow("SELECT COUNT(*),MAX(created_at) FROM audit_log WHERE machine_id=?", machineID).Scan(&count, &last); err != nil {
			t.Fatal(err)
		}
		want := start
		if !at.Before(start.Add(webhookAnomalyInterval)) {
			want = at
		}
		if count != 1 || last != store.Time(want) {
			t.Fatalf("got %d rows and latest timestamp %d, want one row at %d", count, last, store.Time(want))
		}
	}
}
