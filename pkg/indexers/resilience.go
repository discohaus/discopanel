package indexers

import (
	"container/list"
	"context"
	"math/rand/v2"
	"net/http"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"
)

// Default rate limit when an indexer declares none
const (
	defaultPerSec = 5
	defaultBurst  = 5
)

// Default retry, cache, and size limit settings
var (
	maxAttempts      = 4
	baseBackoff      = 500 * time.Millisecond
	maxBackoff       = 15 * time.Second
	minRateCooldown  = 2 * time.Second
	maxRetryAfter    = 2 * time.Minute
	maxResponseBytes = int64(64 << 20)
	maxCachedBody    = 2 << 20
	maxEtagBytes     = 16 << 20
	maxStates        = 8
)

// Shared rate limiter, singleflight, and ETag cache per credential
type sharedState struct {
	limiter *rate.Limiter
	flights singleflight.Group
	lruEl   *list.Element

	mu            sync.Mutex
	cooldownUntil time.Time

	etagMu    sync.Mutex
	etags     map[string]*list.Element
	etagLRU   *list.List
	etagBytes int
}

type etagEntry struct {
	url  string
	etag string
	body []byte
}

// Returns approximate memory footprint of a cache entry
func (e *etagEntry) size() int {
	return len(e.url) + len(e.etag) + len(e.body)
}

var (
	statesMu  sync.Mutex
	states    = map[string]*sharedState{}
	statesLRU = list.New()
)

// Returns shared state for a credential with LRU eviction
func stateFor(indexer, credential string) *sharedState {
	statesMu.Lock()
	defer statesMu.Unlock()
	key := indexer + "\x00" + credential
	if s, ok := states[key]; ok {
		statesLRU.MoveToFront(s.lruEl)
		return s
	}
	perSec, burst := rate.Limit(defaultPerSec), defaultBurst
	if info, ok := LookupIndexer(indexer); ok && info.RequestsPerSec > 0 {
		perSec, burst = rate.Limit(info.RequestsPerSec), info.RequestBurst
	}
	s := &sharedState{
		limiter: rate.NewLimiter(perSec, burst),
		etags:   map[string]*list.Element{},
		etagLRU: list.New(),
	}
	s.lruEl = statesLRU.PushFront(key)
	states[key] = s
	for len(states) > maxStates {
		oldest := statesLRU.Back()
		delete(states, statesLRU.Remove(oldest).(string))
	}
	return s
}

// Waits until any active rate-limit cooldown expires
func (s *sharedState) waitCooldown(ctx context.Context) error {
	for {
		s.mu.Lock()
		wait := time.Until(s.cooldownUntil)
		s.mu.Unlock()
		if wait <= 0 {
			return nil
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// Sets a shared cooldown after an HTTP 429 response
func (s *sharedState) startCooldown(d time.Duration) {
	if d <= 0 {
		return
	}
	if d > maxRetryAfter {
		d = maxRetryAfter
	}
	until := time.Now().Add(d)
	s.mu.Lock()
	if until.After(s.cooldownUntil) {
		s.cooldownUntil = until
	}
	s.mu.Unlock()
}

// Looks up cached ETag and response body for url
func (s *sharedState) cachedETag(url string) (string, []byte, bool) {
	s.etagMu.Lock()
	defer s.etagMu.Unlock()
	el, ok := s.etags[url]
	if !ok {
		return "", nil, false
	}
	s.etagLRU.MoveToFront(el)
	e := el.Value.(*etagEntry)
	return e.etag, e.body, true
}

// Stores an ETag and response body within cache budget
func (s *sharedState) storeETag(url, etag string, body []byte) {
	if etag == "" || len(body) > maxCachedBody {
		return
	}
	s.etagMu.Lock()
	defer s.etagMu.Unlock()
	if el, ok := s.etags[url]; ok {
		e := el.Value.(*etagEntry)
		s.etagBytes -= e.size()
		e.etag, e.body = etag, body
		s.etagBytes += e.size()
		s.etagLRU.MoveToFront(el)
	} else {
		e := &etagEntry{url: url, etag: etag, body: body}
		s.etags[url] = s.etagLRU.PushFront(e)
		s.etagBytes += e.size()
	}
	for s.etagBytes > maxEtagBytes {
		oldest := s.etagLRU.Back()
		if oldest == nil {
			return
		}
		e := s.etagLRU.Remove(oldest).(*etagEntry)
		delete(s.etags, e.url)
		s.etagBytes -= e.size()
	}
}

// Parses Retry-After header as seconds or HTTP date
func retryAfter(h http.Header) time.Duration {
	v := h.Get("Retry-After")
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return time.Until(t)
	}
	return 0
}

// Computes jittered exponential backoff for retry attempt
func backoffDelay(attempt int) time.Duration {
	d := baseBackoff << attempt
	if d > maxBackoff {
		d = maxBackoff
	}
	return d + rand.N(d/2+1)
}

// Sleeps for duration d or until ctx cancels
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
