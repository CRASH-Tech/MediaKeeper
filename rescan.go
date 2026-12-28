package main

import (
	"sync"
	"time"
)

// rescanned is something built by reading the library folders — the
// catalogue, the DLNA tree — and built anew when it gets old, so that new
// files show up without a restart.
//
// On a large library, or one on a network disk, a scan takes long. Nobody
// waits for it only because the last one is old: it runs in the background,
// and requests are answered with what is known meanwhile. When something is
// known to have changed (invalidate), the next request does wait: a page
// must not show a file under the name it had before it was renamed.
type rescanned[T any] struct {
	after time.Duration // the age at which it is built anew

	mu      sync.Mutex
	have    bool
	value   T
	at      time.Time // when it was built; zero after invalidate
	changes int       // counts the invalidations: a scan that began before one is worth nothing
	running bool
}

// rescanPatience is how long the request that starts a scan in the
// background waits for it all the same: most libraries are read sooner, and
// a new file is then there at the first look.
const rescanPatience = 700 * time.Millisecond

// get returns the current value. scan builds a new one; accept is called
// with it (and the one before) when it is put into use, one at a time.
func (r *rescanned[T]) get(scan func() T, accept func(old, new T)) T {
	r.mu.Lock()
	defer r.mu.Unlock()
	use := func(v T) {
		accept(r.value, v)
		r.value, r.have, r.at = v, true, time.Now()
	}
	if !r.have || r.at.IsZero() {
		use(scan())
		return r.value
	}
	if time.Since(r.at) < r.after || r.running {
		return r.value
	}
	r.running = true
	changes, ready := r.changes, make(chan struct{})
	go func() {
		defer close(ready)
		v := scan()
		r.mu.Lock()
		defer r.mu.Unlock()
		r.running = false
		if r.changes == changes {
			use(v)
		}
	}()
	r.mu.Unlock()
	select {
	case <-ready:
	case <-time.After(rescanPatience):
	}
	r.mu.Lock()
	return r.value
}

// invalidate makes the next request wait for a new scan.
func (r *rescanned[T]) invalidate() {
	r.mu.Lock()
	r.at = time.Time{}
	r.changes++
	r.mu.Unlock()
}
