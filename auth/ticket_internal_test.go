package auth

import (
	"fmt"
	"testing"
	"time"
)

// Tickets nobody used are only dropped when another is stored. Without that
// a client that asks for tickets and never connects would grow the map
// without bound.
func TestTheMemoryStoreDropsTicketsNobodyUsed(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	store := NewMemoryTicketStore()
	store.now = func() time.Time { return at }
	ctx := t.Context()

	for i := range 100 {
		if err := store.Put(ctx, fmt.Sprintf("unused-%d", i), []byte("v"), 30*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(store.tickets); got != 100 {
		t.Fatalf("the store holds %d tickets, want the 100 that have not expired", got)
	}

	at = at.Add(31 * time.Second)
	if err := store.Put(ctx, "fresh", []byte("v"), 30*time.Second); err != nil {
		t.Fatal(err)
	}
	if got := len(store.tickets); got != 1 {
		t.Errorf("the store holds %d tickets after they expired, want only the new one", got)
	}
}
