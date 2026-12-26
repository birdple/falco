package handlers

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/birdple/falco/internal/config"
)

const (
	admissionMaxOperations       = 8
	admissionMaxWaiters          = 32
	admissionMaxBytes      int64 = 512 << 20
	admissionTimeout             = time.Second
	maxStoredSourceBytes   int64 = 64 << 20
)

type admissionController struct {
	mu            sync.Mutex
	active        int
	bytes         int64
	waiting       int
	changed       chan struct{}
	maxOperations int
	maxWaiters    int
	maxBytes      int64
	timeout       time.Duration
}

func newAdmissionController(cfg *config.Config) *admissionController {
	a := &admissionController{changed: make(chan struct{}), maxOperations: admissionMaxOperations, maxWaiters: admissionMaxWaiters, maxBytes: admissionMaxBytes, timeout: admissionTimeout}
	if cfg != nil {
		p := cfg.Processing
		if p.MaxInFlight > 0 {
			a.maxOperations = p.MaxInFlight
		}
		if p.MaxQueued > 0 {
			a.maxWaiters = p.MaxQueued
		}
		if p.MemoryMB > 0 {
			a.maxBytes = int64(p.MemoryMB) << 20
		}
		if p.QueueTimeoutMS > 0 {
			a.timeout = time.Duration(p.QueueTimeoutMS) * time.Millisecond
		}
	}
	return a
}
func (h *Handler) maxSourceBytes() int64 {
	if h.config != nil && h.config.Processing.MaxSourceSizeMB > 0 {
		return int64(h.config.Processing.MaxSourceSizeMB) << 20
	}
	return maxStoredSourceBytes
}

func (h *Handler) admit(ctx context.Context, bytes int64) (func(), *fetchError) {
	busy := func() (func(), *fetchError) {
		return nil, &fetchError{http.StatusServiceUnavailable, "PROCESSING_BUSY", "Image processing is busy, retry later"}
	}
	a := h.admission
	if a == nil || bytes < 0 || bytes > a.maxBytes {
		return busy()
	}
	timer := time.NewTimer(a.timeout)
	defer timer.Stop()
	a.mu.Lock()
	queued := false
	for {
		if ctx.Err() != nil {
			if queued {
				a.waiting--
			}
			a.mu.Unlock()
			return busy()
		}
		if a.active < a.maxOperations && bytes <= a.maxBytes-a.bytes {
			if queued {
				a.waiting--
			}
			a.active++
			a.bytes += bytes
			a.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					a.mu.Lock()
					a.active--
					a.bytes -= bytes
					close(a.changed)
					a.changed = make(chan struct{})
					a.mu.Unlock()
				})
			}, nil
		}
		if !queued {
			if a.waiting >= a.maxWaiters {
				a.mu.Unlock()
				return busy()
			}
			a.waiting++
			queued = true
		}
		changed := a.changed
		a.mu.Unlock()
		select {
		case <-ctx.Done():
			a.mu.Lock()
			a.waiting--
			a.mu.Unlock()
			return busy()
		case <-timer.C:
			a.mu.Lock()
			a.waiting--
			a.mu.Unlock()
			return busy()
		case <-changed:
			a.mu.Lock()
		}
	}
}
