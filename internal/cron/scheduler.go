package cron

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/cache/limiter"
)

const (
	defaultCronLockTTL = 10 * time.Minute
	minCronLockTTL     = 2 * time.Minute
	maxCronLockTTL     = 15 * time.Minute
)

// CronJob represents an individual background maintenance task.
type CronJob interface {
	Name() string
	Interval() time.Duration
	Run(ctx context.Context) error
}

// Scheduler orchestrates periodic background cron jobs with graceful shutdown,
// panic recovery, and optional distributed multi-pod lock mutual exclusion.
type Scheduler struct {
	mu      sync.Mutex
	jobs    []CronJob
	wg      sync.WaitGroup
	ctx     context.Context
	cancel  context.CancelFunc
	locks   limiter.MultiPodLockCoordinator
	ownerID string
}

// NewScheduler creates an initialized cron scheduler.
func NewScheduler() *Scheduler {
	return &Scheduler{
		jobs:    make([]CronJob, 0),
		ownerID: uuid.NewString(),
	}
}

// WithLockCoordinator attaches a distributed MultiPodLockCoordinator so autoscaled
// worker replicas acquire `cron:<job.Name()>` before executing each tick.
func (s *Scheduler) WithLockCoordinator(locks limiter.MultiPodLockCoordinator) *Scheduler {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.locks = locks
	return s
}

// Register adds a cron job to the scheduler schedule.
func (s *Scheduler) Register(job CronJob) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs = append(s.jobs, job)
}

// Start launches all registered cron job routines concurrently.
func (s *Scheduler) Start(parentCtx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.ctx, s.cancel = context.WithCancel(parentCtx)

	for _, job := range s.jobs {
		s.wg.Add(1)
		go s.runJobLoop(job)
	}

	slog.Info("Background cron scheduler started", "registered_jobs", len(s.jobs), "distributed_lock_enabled", s.locks != nil)
}

func (s *Scheduler) runJobLoop(job CronJob) {
	defer s.wg.Done()

	if job == nil {
		slog.Warn("Skipping nil cron job registration")
		return
	}

	interval := job.Interval()
	if interval <= 0 {
		slog.Warn("Skipping cron job with non-positive interval", "job", job.Name(), "interval", interval)
		return
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// Run immediately on startup
	s.executeSafely(job)

	for {
		select {
		case <-s.ctx.Done():
			slog.Debug("Cron job stopping on context cancellation", "job", job.Name())
			return
		case <-ticker.C:
			s.executeSafely(job)
		}
	}
}

func cronLockTTL(interval time.Duration) time.Duration {
	if interval <= 0 {
		return defaultCronLockTTL
	}
	if interval < minCronLockTTL {
		return minCronLockTTL
	}
	if interval > maxCronLockTTL {
		return maxCronLockTTL
	}
	return interval
}

func (s *Scheduler) executeSafely(job CronJob) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("Cron job panicked", "job", job.Name(), "panic", fmt.Sprintf("%v", r))
		}
	}()

	var (
		heldLock *limiter.DistributedLock
		lockDone chan struct{}
		stopBeat context.CancelFunc
	)

	s.mu.Lock()
	locks := s.locks
	owner := s.ownerID
	s.mu.Unlock()

	if locks != nil {
		ttl := cronLockTTL(job.Interval())
		lockKey := "cron:" + job.Name()
		lock, err := locks.Acquire(s.ctx, lockKey, owner, ttl)
		if err != nil {
			slog.Debug("Cron tick skipped: distributed lock unavailable or held by another worker",
				"job", job.Name(), "error", err)
			return
		}
		heldLock = lock

		hbCtx, hbCancel := context.WithCancel(s.ctx)
		stopBeat = hbCancel
		lockDone = make(chan struct{})
		go func(ttlVal time.Duration) {
			defer close(lockDone)
			renewEvery := ttlVal / 3
			if renewEvery < time.Second {
				renewEvery = time.Second
			}
			ticker := time.NewTicker(renewEvery)
			defer ticker.Stop()
			for {
				select {
				case <-hbCtx.Done():
					return
				case <-ticker.C:
					_ = locks.Extend(hbCtx, heldLock, ttlVal)
				}
			}
		}(ttl)

		defer func() {
			if stopBeat != nil {
				stopBeat()
			}
			if lockDone != nil {
				<-lockDone
			}
			relCtx, relCancel := context.WithTimeout(context.WithoutCancel(s.ctx), 3*time.Second)
			defer relCancel()
			_ = locks.Release(relCtx, heldLock)
		}()
	}

	start := time.Now()
	if err := job.Run(s.ctx); err != nil {
		if s.ctx.Err() != nil {
			return
		}
		slog.Warn("Cron job encountered an error", "job", job.Name(), "error", err, "duration", time.Since(start))
	} else {
		slog.Debug("Cron job completed successfully", "job", job.Name(), "duration", time.Since(start))
	}
}

// Stop gracefully signals all running cron jobs to terminate and waits for completion.
func (s *Scheduler) Stop() {
	s.mu.Lock()
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Unlock()

	s.wg.Wait()
	slog.Info("Background cron scheduler stopped cleanly")
}
