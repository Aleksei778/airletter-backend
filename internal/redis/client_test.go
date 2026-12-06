package redis

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestSendSlotKeepsCooldownPerUser(t *testing.T) {
	server := miniredis.RunT(t)
	c := &Client{rdb: redis.NewClient(&redis.Options{Addr: server.Addr()})}
	t.Cleanup(func() { _ = c.Close() })
	ctx := t.Context()
	lease := 3 * time.Minute

	assertBlocked := func(userID uint) {
		t.Helper()
		waitCtx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
		defer cancel()
		if _, err := c.AcquireSendSlot(waitCtx, userID, lease); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("acquire reserved slot: got %v, want deadline exceeded", err)
		}
	}

	release, err := c.AcquireSendSlot(ctx, 1, lease)
	if err != nil {
		t.Fatal(err)
	}
	assertBlocked(1)
	if _, err := c.AcquireSendSlot(ctx, 2, lease); err != nil {
		t.Fatalf("acquire slot for another user: %v", err)
	}
	if err := release(ctx, 60*time.Second); err != nil {
		t.Fatal(err)
	}
	server.FastForward(59 * time.Second)
	assertBlocked(1)
	server.FastForward(time.Second)
	nextRelease, err := c.AcquireSendSlot(ctx, 1, lease)
	if err != nil {
		t.Fatalf("acquire slot after cooldown: %v", err)
	}
	if err := release(ctx, 0); err != nil {
		t.Fatal(err)
	}
	assertBlocked(1)
	if err := nextRelease(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := c.AcquireSendSlot(ctx, 1, lease); err != nil {
		t.Fatalf("acquire slot released without a send: %v", err)
	}
}
