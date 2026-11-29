package store

// The pool is not left at pgx's default of the larger of 4 and the CPU count (ADR-0025, round 3): on a two-CPU host the whole module (the drainer, the status reads of
// a big job, the cancel's chunks, the maintenance loops) shared FOUR connections, and a handful of slow reads is enough to make everything else, the cancel's answer
// included, wait for one. OpenPG raises the pool to poolFloor unless the DSN names a size itself. Over real Postgres (the pool is built by connecting).

import (
	"context"
	"strings"
	"testing"

	"github.com/coldmail-verify/control-plane/internal/testpg"
)

func TestOpenPG_ThePoolIsAtLeastTheFloor_UnlessTheDSNNamesASize(t *testing.T) {
	ctx := context.Background()
	dsn := testpg.Scratch(t, 0)

	pg, err := OpenPG(ctx, dsn)
	if err != nil {
		t.Fatalf("OpenPG: %v", err)
	}
	t.Cleanup(pg.Close)
	if got := pg.Pool().Config().MaxConns; got < poolFloor {
		t.Errorf("the pool holds at most %d connection(s), want at least %d", got, poolFloor)
	}

	// CONTROL: a DSN that names a size is obeyed, smaller or larger than the floor.
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	for _, want := range []int32{3, 40} {
		sized, err := OpenPG(ctx, dsn+sep+"pool_max_conns="+map[int32]string{3: "3", 40: "40"}[want])
		if err != nil {
			t.Fatalf("OpenPG(pool_max_conns=%d): %v", want, err)
		}
		if got := sized.Pool().Config().MaxConns; got != want {
			t.Errorf("pool_max_conns=%d gave a pool of %d", want, got)
		}
		sized.Close()
	}
}
