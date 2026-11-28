package queue

import (
	"testing"
	"time"
)

func TestFinanceTickRunsAt2355Jakarta(t *testing.T) {
	loc := jakarta()
	schedule := dailyAt{hour: 23, minute: 55, loc: loc}

	noon := time.Date(2026, 11, 29, 12, 0, 0, 0, loc)
	next := schedule.Next(noon)
	if want := time.Date(2026, 11, 29, 23, 55, 0, 0, loc); !next.Equal(want) {
		t.Fatalf("noon next = %s, want %s", next, want)
	}

	late := time.Date(2026, 11, 29, 23, 56, 0, 0, loc)
	next = schedule.Next(late)
	if want := time.Date(2026, 11, 30, 23, 55, 0, 0, loc); !next.Equal(want) {
		t.Fatalf("late next = %s, want %s", next, want)
	}
}
