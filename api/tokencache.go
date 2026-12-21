package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// ANCHOR: token_cache

const (
	answerLife = 5 * time.Second
	// The marker must outlive every answer from before it. A request can stand still between reading and storing, but
	// after 10 s its answer is older than 5 s for every ledger whose clock is less than 5 s wrong, and gets refused.
	overLife = 10 * time.Second
	overMark = "over"
)

// tokenCache remembers whose token it is, in the distributed cache. It's never needed: if anything about it is wrong,
// Postgres knows the answer.
type tokenCache struct {
	flights                          *flights
	cache                            *cache
	key                              []byte // for the seals. Only the ledgers have it.
	ask                              func(ctx context.Context, token string) (principal, time.Duration, error)
	now                              func() time.Time
	log                              *slog.Logger
	hits, misses, failures, badSeals atomic.Int64
}

// answer is what we store.
type answer struct {
	Who  principal
	At   int64 // when Postgres was asked: by the ledger's clock, in ms
	Life int64 // how long it counts, in ms
}

func (a *App) rememberTokens(c *cache, key string) {
	a.tokens = newTokenCache(c, key, a.lookUp, a.log)
}

func newTokenCache(c *cache, key string, ask func(context.Context, string) (principal, time.Duration, error), log *slog.Logger) *tokenCache {
	t := &tokenCache{cache: c, key: []byte(key), ask: ask, now: time.Now, log: log}
	t.flights = newFlights(t.look)
	return t
}

func (t *tokenCache) look(ctx context.Context, token string) (principal, error) {
	hash := hashToken(token)
	if p, known := t.recall(hash); known {
		return p, nil
	}
	at := t.now() // before asking: the answer may be old by the time that it arrives
	p, left, err := t.ask(ctx, token)
	if err != nil {
		return principal{}, err // "not known" is one of these, and isn't stored
	}
	t.store(hash, p, at, left)
	return p, nil
}

func (t *tokenCache) recall(hash []byte) (p principal, known bool) {
	replies, err := t.cache.do(time.Now().Add(t.cache.timeout), []string{"GET", cacheName(hash)})
	if err != nil {
		t.failures.Add(1)
		return principal{}, false
	}
	value, found := replies[0].(string)
	switch {
	case replies[0] == nil || value == overMark: // a marker needs no seal, because all it does is send us to Postgres
		t.misses.Add(1)
		return principal{}, false
	case !found:
		t.failures.Add(1)
		return principal{}, false
	}
	p, fresh, genuine := t.open(hash, value)
	switch {
	case !genuine:
		t.badSeals.Add(1)
	case !fresh:
		t.misses.Add(1)
	default:
		t.hits.Add(1)
	}
	return p, genuine && fresh
}

func (t *tokenCache) store(hash []byte, p principal, at time.Time, left time.Duration) {
	life := min(answerLife, left).Milliseconds()
	if life < 1 {
		return
	}
	// NX: only where there's nothing yet. If the user has logged out since we asked Postgres, there's a marker. If this
	// fails, nothing is lost but time.
	t.cache.do(time.Now().Add(t.cache.timeout), []string{"SET", cacheName(hash),
		t.seal(hash, answer{p, at.UnixMilli(), life}), "PX", strconv.FormatInt(life, 10), "NX"})
}

// ANCHOR_END: token_cache

// cacheName doesn't use the key of the seals. With one, a ledger that already has a new key would write its markers
// where the others don't look.
func cacheName(hash []byte) string {
	sum := sha256.Sum256(append([]byte("ledger:token:"), hash...)) // whoever sees it must not learn what Postgres stores
	return "ledger:token:" + hex.EncodeToString(sum[:])
}

// ANCHOR: seal

// seal signs the answer together with the token that it belongs to. The value is the signature, and then the answer.
func (t *tokenCache) seal(hash []byte, a answer) string {
	text, _ := json.Marshal(a) // strings, numbers and booleans: can't fail
	return string(t.sign(hash, text)) + string(text)
}

func (t *tokenCache) sign(hash, text []byte) []byte {
	mac := hmac.New(sha256.New, t.key)
	mac.Write(hash) // always 32 bytes, so it's clear where the text begins
	mac.Write(text)
	return mac.Sum(nil)
}

// open checks everything before it believes anything. The cache deletes old answers by itself, but somebody who can
// write to it could put one back. So our own clock decides. An answer from the future comes from a ledger whose clock is
// ahead of ours. Refusing it costs one question to Postgres, and accepting it would mean guessing by how much.
func (t *tokenCache) open(hash []byte, value string) (p principal, fresh, genuine bool) {
	if len(value) < sha256.Size || !hmac.Equal([]byte(value[:sha256.Size]), t.sign(hash, []byte(value[sha256.Size:]))) {
		return principal{}, false, false
	}
	var a answer
	if err := json.Unmarshal([]byte(value[sha256.Size:]), &a); err != nil {
		return principal{}, false, false
	}
	age := t.now().UnixMilli() - a.At
	return a.Who, age >= 0 && age < a.Life, true
}

// ANCHOR_END: seal

// ANCHOR: over

// over writes the marker "this one is over", after Postgres knows it. Without NX, so that it replaces an answer.
func (t *tokenCache) over(hash []byte) {
	mark := func() bool {
		// Not with do, which would refuse to try for a second after a failure. This can't wait.
		replies, err := t.cache.trip(time.Now().Add(t.cache.timeout),
			[]string{"SET", cacheName(hash), overMark, "PX", strconv.FormatInt(overLife.Milliseconds(), 10)})
		return err == nil && replies[0] == "OK"
	}
	if mark() {
		return
	}
	// The cache is away, or nobody leads this key at the moment. The old answer may still be in there. So keep trying for
	// as long as it could live, but don't let the user wait for that.
	t.log.Warn("logged out, but the cache can't be told: the token may still work for up to 5 seconds")
	go func() {
		for end := time.Now().Add(answerLife); time.Now().Before(end) && !mark(); {
			time.Sleep(100 * time.Millisecond)
		}
	}()
}

// ANCHOR_END: over

// ANCHOR: flights

// flights lets many requests with the same token share one question.
//
// A request may only join a flight that hasn't taken off yet. The one in the air may have read its answer before the
// user logged out, and a request that was sent after logging out must not get that answer. So there's at most one flight
// in the air for each token, and whoever comes meanwhile waits for the next one, together.
type flights struct {
	look func(ctx context.Context, token string) (principal, error)

	mu   sync.Mutex
	next map[string]*flight // by token. A nil means that one is in the air, and that nobody waits for another.
}

type flight struct {
	ctx     context.Context // its own, because whoever asked first may hang up, and the others still want the answer
	cancel  context.CancelFunc
	waiting int
	done    chan struct{}
	p       principal
	err     error
}

func newFlights(look func(context.Context, string) (principal, error)) *flights {
	return &flights{look: look, next: map[string]*flight{}}
}

func (f *flights) who(ctx context.Context, token string) (principal, error) {
	f.mu.Lock()
	mine, inTheAir := f.next[token]
	if mine == nil {
		mine = &flight{done: make(chan struct{})}
		mine.ctx, mine.cancel = context.WithCancel(context.Background())
		f.next[token] = mine
		if !inTheAir {
			go f.fly(token)
		}
	}
	mine.waiting++
	f.mu.Unlock()

	select {
	case <-mine.done:
		return mine.p, mine.err
	case <-ctx.Done():
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if mine.waiting--; mine.waiting == 0 { // nobody wants it any more
		mine.cancel()
		if f.next[token] == mine {
			f.next[token] = nil
		}
	}
	return principal{}, ctx.Err()
}

// fly makes one flight after the other, until nobody is waiting.
func (f *flights) fly(token string) {
	for {
		f.mu.Lock()
		current := f.next[token]
		if current == nil {
			delete(f.next, token)
			f.mu.Unlock()
			return
		}
		f.next[token] = nil // from here on, nobody can join
		f.mu.Unlock()

		ctx, cancel := context.WithTimeout(current.ctx, requestTimeout)
		current.p, current.err = f.look(ctx, token)
		cancel()
		current.cancel()
		close(current.done)
	}
}

// ANCHOR_END: flights
