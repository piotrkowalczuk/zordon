package daemon

import (
	"testing"
	"time"
)

func TestReapGroup_panicsOnInvalidPGID(t *testing.T) {
	cases := map[string]int{
		"zero":        0,
		"one":         1,
		"minus-one":   -1,
		"negative-42": -42,
	}

	for hint, pgid := range cases {
		t.Run(hint, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatalf("ReapGroup(%d) did not panic", pgid)
				}
			}()
			exited := make(chan struct{})
			close(exited)
			_ = ReapGroup(pgid, 10*time.Millisecond, exited)
		})
	}
}
