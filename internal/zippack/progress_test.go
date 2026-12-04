package zippack_test

import (
	"testing"

	"github.com/tileforge/octoconv-worker-archive/internal/zippack"
)

func TestPercent_InputBytesCap99(t *testing.T) {
	var partial zippack.Meter
	got, post := zippack.Percent(&partial, 600, 1000, true)
	if !post || got == nil || *got != 60 {
		t.Fatalf("600 of 1000 = %v post=%v, want 60", got, post)
	}
	var full zippack.Meter
	got, post = zippack.Percent(&full, 1000, 1000, true)
	if !post || got == nil || *got != 99 {
		t.Fatalf("full total = %v post=%v, want 99", got, post)
	}
	if *got == 100 {
		t.Fatal("returned 100")
	}
}

func TestPercent_ZeroTotal(t *testing.T) {
	var meter zippack.Meter
	got, post := zippack.Percent(&meter, 0, 0, true)
	if !post || got == nil || *got != 0 {
		t.Fatalf("zero total = %v post=%v, want 0", got, post)
	}
	var fresh zippack.Meter
	again, post := zippack.Percent(&fresh, 5, 0, true)
	if !post || again == nil || *again != 0 {
		t.Fatalf("nonzero processed with zero total = %v post=%v, want 0", again, post)
	}
}

func TestPercent_UnknownStaysNull(t *testing.T) {
	var meter zippack.Meter
	got, post := zippack.Percent(&meter, 0, 0, false)
	if !post || got != nil {
		t.Fatalf("unknown = %v post=%v, want null", got, post)
	}
	later, post := zippack.Percent(&meter, 600, 1000, true)
	if post || later != nil {
		t.Fatalf("after null = %v post=%v, want no number", later, post)
	}
}

func TestPercent_DoesNotMoveBackwards(t *testing.T) {
	var meter zippack.Meter
	first, post := zippack.Percent(&meter, 800, 1000, true)
	if !post || first == nil || *first != 80 {
		t.Fatalf("first = %v post=%v, want 80", first, post)
	}
	lower, post := zippack.Percent(&meter, 100, 1000, true)
	if post || lower != nil {
		t.Fatalf("lower = %v post=%v, want no post", lower, post)
	}
}
