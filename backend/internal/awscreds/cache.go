package awscreds

import (
	"context"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

// cache holds role sessions in process memory only: nothing is written to
// the state store or to disk. An entry is served until its Expires. A miss
// runs one exchange however many callers wait for the same key; a failed
// exchange is not cached.
type cache struct {
	mu      sync.Mutex
	max     int
	entries map[string]aws.Credentials
	flights map[string]*flight
}

// flight is one exchange in progress.
type flight struct {
	done  chan struct{}
	creds aws.Credentials
	err   error
}

func newCache(maxEntries int) *cache {
	return &cache{max: maxEntries, entries: map[string]aws.Credentials{}, flights: map[string]*flight{}}
}

// get returns the entry of key valid at now, or the result of exchange.
func (c *cache) get(
	ctx context.Context, key string, now time.Time, exchange func() (aws.Credentials, error),
) (aws.Credentials, error) {
	c.mu.Lock()

	if creds, ok := c.entries[key]; ok {
		if now.Before(creds.Expires) {
			c.mu.Unlock()

			return creds, nil
		}

		delete(c.entries, key)
	}

	f, ok := c.flights[key]
	if !ok {
		f = &flight{done: make(chan struct{})}
		c.flights[key] = f

		go c.run(key, f, now, exchange)
	}

	c.mu.Unlock()

	select {
	case <-f.done:
		return f.creds, f.err
	case <-ctx.Done():
		return aws.Credentials{}, ctx.Err()
	}
}

func (c *cache) run(key string, f *flight, now time.Time, exchange func() (aws.Credentials, error)) {
	f.creds, f.err = exchange()

	c.mu.Lock()
	delete(c.flights, key)

	if f.err == nil {
		c.put(key, f.creds, now)
	}

	c.mu.Unlock()
	close(f.done)
}

// put stores an entry, first making room: expired entries go, then the ones
// closest to their expiry. The caller holds the lock.
func (c *cache) put(key string, creds aws.Credentials, now time.Time) {
	if c.max <= 0 {
		return
	}

	if _, ok := c.entries[key]; !ok && len(c.entries) >= c.max {
		for k, e := range c.entries {
			if !now.Before(e.Expires) {
				delete(c.entries, k)
			}
		}
	}

	for len(c.entries) >= c.max {
		if _, ok := c.entries[key]; ok {
			break
		}

		oldest, found := "", false
		for k, e := range c.entries {
			if !found || e.Expires.Before(c.entries[oldest].Expires) {
				oldest, found = k, true
			}
		}

		delete(c.entries, oldest)
	}

	c.entries[key] = creds
}

// size is the number of cached sessions.
func (c *cache) size() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return len(c.entries)
}
