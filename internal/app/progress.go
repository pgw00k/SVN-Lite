// 更新参数及并发安全的进度输出。
package app

import (
	"fmt"
	"sync"
	"time"
)

type UpdateOptions struct {
	Verbose         bool
	ProgressEvery   time.Duration
	Workers         int
	BatchSize       int
	DiffRetries     int
	DiffIdleTimeout time.Duration
	DiffOnly        bool
	FileRetries     int
	RetryDelay      time.Duration
	Prefetch        bool
}

type progressReporter struct {
	enabled  bool
	interval time.Duration
	mu       sync.Mutex
	start    time.Time
}

func newProgressReporter(opts UpdateOptions) *progressReporter {
	interval := opts.ProgressEvery
	if interval <= 0 {
		interval = 5 * time.Second
	}
	return &progressReporter{enabled: opts.Verbose, interval: interval, start: time.Now()}
}

func (p *progressReporter) log(format string, args ...any) {
	if !p.enabled {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	fmt.Printf("[%s] ", time.Since(p.start).Round(time.Second))
	fmt.Printf(format+"\n", args...)
}

func (p *progressReporter) heartbeat(label string, parsed func() int64, done <-chan struct{}) {
	if !p.enabled {
		return
	}
	ticker := time.NewTicker(p.interval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				p.log("%s still running, %d paths parsed in this attempt", label, parsed())
			}
		}
	}()
}
