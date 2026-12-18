package wsgrant

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// Bounds of key retrieval. They are those of internal/identity: one
// document of at most 1 MiB and 100 keys, fetched from the configured
// address without following a redirect.
const (
	fetchTimeout = 10 * time.Second
	maxDocument  = 1 << 20
	maxKeys      = 100
	// minRefresh is the least time between two fetches of one key set,
	// whatever grants arrive: an unknown kid causes one fetch, not a flood.
	minRefresh = time.Minute
	// refreshAfter is the age at which a cached key set is fetched again
	// before it is used.
	refreshAfter = 15 * time.Minute
	// maxStale is the age beyond which a cached key set is not used when
	// its address cannot be reached.
	maxStale = time.Hour
)

// errKeysUnavailable: the key set cannot be obtained, as opposed to a grant
// signed with a key that is not in it.
var errKeysUnavailable = errors.New("wsgrant: signing keys unavailable")

// errUnknownKey: the key set was obtained and has no usable key of that kid.
var errUnknownKey = errors.New("wsgrant: unknown key")

type keySet struct {
	keys    map[string]*ecdsa.PublicKey
	fetched time.Time
	// tried is the last attempt, successful or not.
	tried time.Time
}

// keyCache holds the key sets of the configured JWKS addresses.
type keyCache struct {
	client *http.Client
	now    func() time.Time

	mu   sync.Mutex
	sets map[string]*keySet
}

func newKeyCache() *keyCache {
	return &keyCache{
		// No redirect: keys come from the configured address and from
		// nowhere it points to.
		client: &http.Client{
			Timeout:       fetchTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		now:  time.Now,
		sets: map[string]*keySet{},
	}
}

// key returns the key of kid from the key set at uri. One caller at a time
// per cache: a grant is rare, and a fetch must not run twice.
func (c *keyCache) key(ctx context.Context, uri, kid string) (*ecdsa.PublicKey, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	set := c.sets[uri]
	if set == nil {
		set = &keySet{}
		c.sets[uri] = set
	}

	now := c.now()
	key, known := set.keys[kid]
	fresh := !set.fetched.IsZero() && now.Sub(set.fetched) < refreshAfter

	if known && fresh {
		return key, nil
	}

	// An unknown kid, or an old set: fetch, at most once a minute.
	if set.tried.IsZero() || now.Sub(set.tried) >= minRefresh {
		set.tried = now

		keys, err := c.fetch(ctx, uri)
		if err == nil {
			set.keys, set.fetched = keys, now
		} else if set.fetched.IsZero() || now.Sub(set.fetched) >= maxStale {
			set.keys = nil

			return nil, fmt.Errorf("%w: %w", errKeysUnavailable, err)
		}
	}

	if set.fetched.IsZero() || now.Sub(set.fetched) >= maxStale {
		return nil, errKeysUnavailable
	}

	if key, known = set.keys[kid]; known {
		return key, nil
	}

	return nil, errUnknownKey
}

func (c *keyCache) fetch(ctx context.Context, uri string) (map[string]*ecdsa.PublicKey, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, uri, http.NoBody)
	if err != nil {
		return nil, errors.New("the JWKS address is not a URL")
	}

	req.Header.Set("Accept", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get the JWKS: %w", err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("get the JWKS: status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDocument+1))
	if err != nil {
		return nil, fmt.Errorf("get the JWKS: %w", err)
	}

	if len(body) > maxDocument {
		return nil, errors.New("the JWKS is too large")
	}

	var doc struct {
		Keys []json.RawMessage `json:"keys"`
	}

	if json.Unmarshal(body, &doc) != nil || len(doc.Keys) == 0 || len(doc.Keys) > maxKeys {
		return nil, errors.New("the JWKS is not a key set of 1 to 100 keys")
	}

	keys := map[string]*ecdsa.PublicKey{}

	// Key by key: one key of a kind this package does not use, or does not
	// know, must not hide the others.
	for _, raw := range doc.Keys {
		var k jose.JSONWebKey
		if k.UnmarshalJSON(raw) != nil || k.KeyID == "" || !k.Valid() {
			continue
		}

		if pub, ok := usableKey(&k); ok {
			keys[k.KeyID] = pub
		}
	}

	if len(keys) == 0 {
		return nil, errors.New("the JWKS has no EC P-256 signing key")
	}

	return keys, nil
}
