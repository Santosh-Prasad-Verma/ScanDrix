package auth_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/scandrix/backend/internal/auth"
)

func TestArgon2idConcurrencySemaphoreReturnsBusy(t *testing.T) {
	restore := auth.SetArgon2ConcurrencyForTest(1, 20*time.Millisecond)
	defer restore()

	hash, err := auth.HashPassword("StrongSecret!123")
	if err != nil {
		t.Fatalf("initial HashPassword failed: %v", err)
	}

	var wg sync.WaitGroup
	var busyCount int
	var mu sync.Mutex

	// Burst 6 concurrent verifications against slot limit=1 and 20ms wait timeout -> some must shed with ErrHashConcurrencySaturated.
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, vErr := auth.VerifyPasswordWithContext(context.Background(), "StrongSecret!123", hash)
			if errors.Is(vErr, auth.ErrHashConcurrencySaturated) {
				mu.Lock()
				busyCount++
				mu.Unlock()
			} else if vErr != nil {
				t.Errorf("unexpected verification error: %v", vErr)
			}
		}()
	}
	wg.Wait()

	if busyCount == 0 {
		t.Fatal("expected at least one concurrent Argon2id verification to shed load with ErrHashConcurrencySaturated")
	}
}
