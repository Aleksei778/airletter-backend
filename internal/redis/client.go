package redis

import (
	"airletter/internal/config"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

type Client struct {
	rdb *redis.Client
}

func NewClient(cfg *config.Config) (*Client, error) {
	opts, err := redis.ParseURL(cfg.RedisURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse redis url: %w", err)
	}

	rdb := redis.NewClient(opts)

	if err := rdb.Ping(context.Background()).Err(); err != nil {
		return nil, fmt.Errorf("failed to connect to redis: %w", err)
	}

	return &Client{rdb: rdb}, nil
}

func (c *Client) DailySentCount(ctx context.Context, userID uint) (int, error) {
	key := dailyKey(userID)
	val, err := c.rdb.Get(ctx, key).Int()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}

	return val, err
}

func (c *Client) IncrDailySentCount(ctx context.Context, userID uint) error {
	key := dailyKey(userID)

	newVal, err := c.rdb.Incr(ctx, key).Result()
	if err != nil {
		return err
	}

	if newVal == 1 {
		// the key is per UTC day, keep it a bit longer than a day
		c.rdb.Expire(ctx, key, 48*time.Hour)
	}

	return nil
}

// NextSendAt is when the user's next email may go out; zero if not set
func (c *Client) NextSendAt(ctx context.Context, userID uint) (time.Time, error) {
	ms, err := c.rdb.Get(ctx, nextSendKey(userID)).Int64()
	if errors.Is(err, redis.Nil) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return time.UnixMilli(ms).UTC(), nil
}

// SetNextSendAt stores when the user's next email may go out. The key lives
// a bit past that moment: once it expires, sending may start right away.
func (c *Client) SetNextSendAt(ctx context.Context, userID uint, at time.Time) error {
	ttl := time.Until(at) + time.Hour
	return c.rdb.Set(ctx, nextSendKey(userID), at.UnixMilli(), ttl).Err()
}

// Releasing a slot starts the cooldown only if the caller still owns it.
var releaseSendSlot = redis.NewScript(`
if redis.call("GET", KEYS[1]) ~= ARGV[1] then
    return 0
end
if tonumber(ARGV[2]) > 0 then
    return redis.call("PEXPIRE", KEYS[1], ARGV[2])
end
return redis.call("DEL", KEYS[1])
`)

// AcquireSendSlot serializes Gmail calls for one account across workers. The
// lease expires if the worker stops, and release keeps the slot reserved for
// the campaign's pause after a send attempt.
func (c *Client) AcquireSendSlot(ctx context.Context, userID uint, lease time.Duration) (func(context.Context, time.Duration) error, error) {
	key := fmt.Sprintf("user:send_slot:%d", userID)
	owner := rand.Text()
	for {
		acquired, err := c.rdb.SetNX(ctx, key, owner, lease).Result()
		if err != nil {
			return nil, err
		}
		if acquired {
			return func(ctx context.Context, pause time.Duration) error {
				return releaseSendSlot.Run(ctx, c.rdb, []string{key}, owner, pause.Milliseconds()).Err()
			}, nil
		}

		remaining, err := c.rdb.PTTL(ctx, key).Result()
		if err != nil {
			return nil, err
		}
		// A running worker can shorten the lease when its Gmail call finishes.
		wait := min(max(remaining, time.Millisecond), time.Second)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
}

// Raw exposes the underlying client for other Redis-backed stores
func (c *Client) Raw() *redis.Client {
	return c.rdb
}

func (c *Client) Close() error {
	return c.rdb.Close()
}

func dailyKey(userID uint) string {
	return fmt.Sprintf("user:sent:%d:%s", userID, time.Now().UTC().Format("2006-01-02"))
}

func nextSendKey(userID uint) string {
	return fmt.Sprintf("user:next_send:%d", userID)
}
