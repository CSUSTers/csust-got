package util

import (
	"math"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEvalDate(t *testing.T) {
	t.Run("Hour and Minute", func(t *testing.T) {
		duration, _ := EvalDuration("2h11m")
		assert.Equal(t, duration, 2*time.Hour+11*time.Minute)
	})

	t.Run("Plain Number Error", func(t *testing.T) {
		evalDuration, err := EvalDuration("1")
		assert.Errorf(t, err, "EvalDuration(\"1\") should get error, but it's ok and result is %v", evalDuration)
	})
}

func TestGetBanCDBoundariesAndConcurrency(t *testing.T) {
	tests := []struct {
		name  string
		input time.Duration
		want  time.Duration
	}{
		{"negative", -5 * time.Second, 0},
		{"zero", 0, 0},
		{"subsecond", 500 * time.Millisecond, 25 * time.Second},
		{"one second avoids div by zero", time.Second, 50 * time.Second},
		{"just above one second avoids spike", 1001 * time.Millisecond, 50 * time.Second},
		{"two seconds", 2 * time.Second, 110 * time.Second},
		{"ten seconds", 10 * time.Second, 580 * time.Second},
		{"sixty seconds", 60 * time.Second, 4619 * time.Second},
		{"two minutes", 120 * time.Second, 11540 * time.Second},
		{"overflow clamps to max duration", time.Duration(math.MaxInt64), time.Duration(math.MaxInt64)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := GetBanCD(tt.input)
			require.GreaterOrEqual(t, got, time.Duration(0))
			require.Equal(t, tt.want, got)
		})
	}

	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for sec := range 20 {
				cd := GetBanCD(time.Duration(idx+sec) * time.Second)
				require.GreaterOrEqual(t, cd, time.Duration(0))
			}
		}(i)
	}
	wg.Wait()
}

func TestTimeZoneCSTAndFallback(t *testing.T) {
	require.NotNil(t, TimeZoneCST)
	ref := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	require.Equal(t, "2026-01-01T08:00:00+08:00", ref.In(TimeZoneCST).Format(time.RFC3339))

	fallback := loadLocationOrFixed("Invalid/Nonexistent_Zone", "CST", 8*60*60)
	require.NotNil(t, fallback)
	require.Equal(t, "2026-01-01T08:00:00+08:00", ref.In(fallback).Format(time.RFC3339))
}
