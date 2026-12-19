package util

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRandBytesConcurrentAccess(t *testing.T) {
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				require.Len(t, RandBytes(), defaultRandStrLength)
			}
		}()
	}
	wg.Wait()
}
