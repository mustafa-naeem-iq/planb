package budget_test

import (
	"errors"
	"testing"

	"planb/internal/budget"
)

func TestParseMemory(t *testing.T) {
	tests := []struct {
		in      string
		want    uint64
		wantErr bool
	}{
		{in: "512B", want: 512},
		{in: "64K", want: 64 * 1024},
		{in: "256M", want: 256 * 1024 * 1024},
		{in: "2G", want: 2 * 1024 * 1024 * 1024},
		{in: "2g", want: 2 * 1024 * 1024 * 1024},
		{in: "1024", want: 1024},
		{in: "0", wantErr: true},
		{in: "-5M", wantErr: true},
		{in: "", wantErr: true},
		{in: "12X", wantErr: true},
	}

	for _, tc := range tests {
		got, err := budget.ParseMemory(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseMemory(%q): expected error, got %d", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseMemory(%q): unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseMemory(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestParseCPU(t *testing.T) {
	tests := []struct {
		in      string
		want    uint64
		wantErr bool
	}{
		{in: "30%", want: 300},
		{in: "100%", want: 1000},
		{in: "250%", want: 2500},
		{in: "500m", want: 500},
		{in: "100m", want: 100},
		{in: "0%", wantErr: true},
		{in: "-10%", wantErr: true},
		{in: "", wantErr: true},
		{in: "abc", wantErr: true},
	}

	for _, tc := range tests {
		got, err := budget.ParseCPU(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseCPU(%q): expected error, got %d", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseCPU(%q): unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseCPU(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestFormatters(t *testing.T) {
	if got := budget.FormatMemory(2 * 1024 * 1024 * 1024); got != "2G" {
		t.Fatalf("FormatMemory(2G) = %q, want 2G", got)
	}
	if got := budget.FormatMemory(256 * 1024 * 1024); got != "256M" {
		t.Fatalf("FormatMemory(256M) = %q, want 256M", got)
	}
	if got := budget.FormatMemory(0); got != "0B" {
		t.Fatalf("FormatMemory(0) = %q, want 0B", got)
	}
	if got := budget.FormatCPU(300); got != "30%" {
		t.Fatalf("FormatCPU(300) = %q, want 30%%", got)
	}
	if got := budget.FormatCPU(125); got != "125m" {
		t.Fatalf("FormatCPU(125) = %q, want 125m", got)
	}
}

func TestPoolConservationInvariant(t *testing.T) {
	pool, err := budget.NewPool(budget.Budget{
		MemoryBytes: 2 * 1024 * 1024 * 1024, // 2G
		CPUMilli:    300,                    // 30%
	})
	if err != nil {
		t.Fatalf("NewPool failed: %v", err)
	}

	// Carve 1G + 10% for child A (like Photoshop getting 1/3 of 30%)
	childA := budget.Budget{MemoryBytes: 1024 * 1024 * 1024, CPUMilli: 100}
	if err := pool.Allocate(childA); err != nil {
		t.Fatalf("Allocate childA failed: %v", err)
	}

	avail := pool.Available()
	if avail.MemoryBytes != 1024*1024*1024 || avail.CPUMilli != 200 {
		t.Fatalf("unexpected available after childA: %+v", avail)
	}

	// Exceeding memory must fail without mutating state
	err = pool.Allocate(budget.Budget{MemoryBytes: 2 * 1024 * 1024 * 1024, CPUMilli: 50})
	if !errors.Is(err, budget.ErrInsufficientMemory) {
		t.Fatalf("expected ErrInsufficientMemory, got %v", err)
	}

	// Exceeding CPU must fail without mutating state
	err = pool.Allocate(budget.Budget{MemoryBytes: 512 * 1024 * 1024, CPUMilli: 250})
	if !errors.Is(err, budget.ErrInsufficientCPU) {
		t.Fatalf("expected ErrInsufficientCPU, got %v", err)
	}

	// Shrinking below currently allocated must fail
	err = pool.Resize(budget.Budget{MemoryBytes: 512 * 1024 * 1024, CPUMilli: 300})
	if !errors.Is(err, budget.ErrBelowAllocated) {
		t.Fatalf("expected ErrBelowAllocated, got %v", err)
	}

	// Release childA reclaims full budget
	pool.Release(childA)
	if got := pool.Available(); got != pool.Total() {
		t.Fatalf("after Release, Available %+v != Total %+v", got, pool.Total())
	}
}
