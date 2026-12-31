package router

import (
	"crypto/sha256"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/awlx/llm-router/internal/config"
)

type principalKind int

const (
	principalOpen principalKind = iota
	principalAdmin
	principalTrusted
	principalGuest
	principalUser
)

type principal struct {
	source *node
	kind   principalKind
	guest  *guestEntry
	limits *guestManager
}

func (p principal) guestName() string {
	if p.guest == nil {
		return ""
	}
	return p.guest.name
}

func (p principal) allowsModel(model string) bool {
	if p.guest == nil {
		return true
	}
	return p.guest.allowsModel(model)
}

type guestEntry struct {
	maxInFlightPerModel int
	allowSponsor        bool
	name                string
	salt                [16]byte
	digest              [sha256.Size]byte
	disabled            bool
	allowAll            bool
	allowed             map[string]bool
	maxInFlight         int
	requestsPerMinute   int
	maxRequestBytes     int64
}

// Only sponsored identities contain a slash. Share their limit across
// direct and imported calls, including during a sponsor name change.
func (g *guestEntry) slotKey() string {
	if node, _, ok := strings.Cut(g.name, "/"); ok {
		return node + "/"
	}
	return g.name
}

func (g *guestEntry) allowsModel(model string) bool {
	if g.allowAll {
		return true
	}
	return g.allowed[model]
}

type guestState struct {
	inFlight   int
	timestamps []time.Time
}

type guestManager struct {
	mu                sync.Mutex
	guests            []*guestEntry
	byName            map[string]*guestEntry
	states            map[string]*guestState
	totalInFlight     int
	globalMaxInFlight int
	now               func() time.Time
	onInFlight        func(guest string, count int)
}

func newGuestManager(cfg config.GuestsConfig, globalMaxInFlight int, onInFlight func(guest string, count int)) (*guestManager, error) {
	manager := &guestManager{
		byName:            make(map[string]*guestEntry),
		states:            make(map[string]*guestState),
		globalMaxInFlight: globalMaxInFlight,
		now:               time.Now,
		onInFlight:        onInFlight,
	}
	if err := manager.load(cfg); err != nil {
		return nil, err
	}
	return manager, nil
}

func compileGuests(cfg config.GuestsConfig) ([]*guestEntry, map[string]*guestEntry, error) {
	if err := cfg.Validate(); err != nil {
		return nil, nil, err
	}
	entries := make([]*guestEntry, 0, len(cfg.Guests))
	byName := make(map[string]*guestEntry, len(cfg.Guests))
	for _, item := range cfg.Guests {
		salt, digest, err := config.ParseGuestKeyHash(item.KeyHash)
		if err != nil {
			return nil, nil, err
		}
		entry := &guestEntry{
			maxInFlightPerModel: item.MaxInFlightPerModel,
			allowSponsor:        item.AllowSponsor,
			name:                item.Name,
			salt:                salt,
			digest:              digest,
			disabled:            item.Disabled,
			maxInFlight:         item.MaxInFlight,
			requestsPerMinute:   item.RequestsPerMinute,
			maxRequestBytes:     item.MaxRequestBytes,
		}
		if len(item.AllowedModels) == 1 && item.AllowedModels[0] == "*" {
			entry.allowAll = true
		} else {
			entry.allowed = make(map[string]bool, len(item.AllowedModels))
			for _, model := range item.AllowedModels {
				entry.allowed[model] = true
			}
		}
		entries = append(entries, entry)
		byName[entry.name] = entry
	}
	return entries, byName, nil
}

// load atomically swaps guest definitions while keeping active in-flight counts and rate windows.
func (m *guestManager) load(cfg config.GuestsConfig) error {
	entries, byName, err := compileGuests(cfg)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.guests = entries
	m.byName = byName
	for name, state := range m.states {
		if _, exists := byName[name]; !exists && state.inFlight == 0 {
			delete(m.states, name)
		}
	}
	return nil
}

// authenticate checks token against all guests without early return to avoid timing leaks.
func (m *guestManager) authenticate(token string) (entry *guestEntry, matchedDisabled bool) {
	m.mu.Lock()
	snapshot := m.guests
	m.mu.Unlock()

	var matched *guestEntry
	for _, candidate := range snapshot {
		if config.VerifyGuestKeyHash(token, candidate.salt, candidate.digest) {
			matched = candidate
		}
	}
	if matched == nil {
		return nil, false
	}
	if matched.disabled {
		return nil, true
	}
	return matched, false
}

// allowRate enforces a sliding 60-second request window for one guest.
func (m *guestManager) allowRate(name string, rpm int) (bool, int) {
	if rpm <= 0 {
		return true, 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	cutoff := now.Add(-time.Minute)
	state := m.stateForLocked(name)
	kept := state.timestamps[:0]
	for _, ts := range state.timestamps {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	state.timestamps = kept
	if len(state.timestamps) >= rpm {
		retryAfter := int(math.Ceil(state.timestamps[0].Add(time.Minute).Sub(now).Seconds()))
		if retryAfter < 1 {
			retryAfter = 1
		}
		return false, retryAfter
	}
	state.timestamps = append(state.timestamps, now)
	return true, 0
}

// acquireSlot checks per-guest and global guest concurrency limits atomically.
func (m *guestManager) acquireSlot(name string, guestMax int) (func(), bool) {
	m.mu.Lock()
	state := m.stateForLocked(name)
	if (guestMax > 0 && state.inFlight >= guestMax) ||
		(m.globalMaxInFlight > 0 && m.totalInFlight >= m.globalMaxInFlight) {
		m.mu.Unlock()
		return nil, false
	}
	state.inFlight++
	m.totalInFlight++
	count := state.inFlight
	onInFlight := m.onInFlight
	m.mu.Unlock()
	if onInFlight != nil {
		onInFlight(name, count)
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			st := m.states[name]
			var remaining int
			if st != nil {
				st.inFlight--
				remaining = st.inFlight
				if st.inFlight == 0 {
					if _, exists := m.byName[name]; !exists {
						delete(m.states, name)
					}
				}
			}
			m.totalInFlight--
			cb := m.onInFlight
			m.mu.Unlock()
			if cb != nil {
				cb(name, remaining)
			}
		})
	}, true
}

func (m *guestManager) enabledCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for _, entry := range m.guests {
		if !entry.disabled {
			count++
		}
	}
	return count
}

func (m *guestManager) stateForLocked(name string) *guestState {
	state := m.states[name]
	if state == nil {
		state = &guestState{}
		m.states[name] = state
	}
	return state
}
