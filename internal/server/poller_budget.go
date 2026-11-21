package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
)

const hourlyGitHubRequests = 1200
const githubRateReserve = 1000

type githubBudget struct {
	Minutes           map[int64]int
	Remaining         *int
	Reset             time.Time
	ResetFromHeader   bool
	RetryAt           time.Time
	RetryReason       string
	SecondaryFailures int
}

type githubPause struct {
	at     time.Time
	reason string
}

func (p *githubPause) Error() string {
	return fmt.Sprintf("%s, resuming at %s", p.reason, p.at.UTC().Format(time.RFC3339))
}

func budgetKey(token string) string {
	hash := sha256.Sum256([]byte(token))
	return "github_budget/" + hex.EncodeToString(hash[:])
}

func (s *Server) readGitHubBudget(ctx context.Context, key string) (githubBudget, error) {
	s.jobs.budgetMu.Lock()
	defer s.jobs.budgetMu.Unlock()
	var budget githubBudget
	_, err := s.Store.GetState(ctx, key, &budget)
	return budget, err
}

func (s *Server) editGitHubBudget(ctx context.Context, key string, edit func(*githubBudget) error) error {
	s.jobs.budgetMu.Lock()
	defer s.jobs.budgetMu.Unlock()
	var budget githubBudget
	if _, err := s.Store.GetState(ctx, key, &budget); err != nil {
		return err
	}
	if err := edit(&budget); err != nil {
		return err
	}
	return s.Store.PutState(ctx, key, budget)
}

func (s *Server) configureGitHubBudget(client *github.Client, key string, onRequest func()) {
	client.BeforeRequest = func(ctx context.Context) error {
		err := s.editGitHubBudget(ctx, key, func(b *githubBudget) error {
			now := s.Now().UTC()
			if pause := b.pause(now, s.jobs.requestLimit); pause != nil {
				return pause
			}
			if b.Minutes == nil {
				b.Minutes = make(map[int64]int)
			}
			minute := now.Truncate(time.Minute).Unix()
			b.Minutes[minute]++
			// Reserve quota before sending, including when requests share a token
			// with enrollment. A failed transport still spent a request.
			if b.Remaining != nil {
				*b.Remaining--
			}
			return nil
		})
		if err == nil && onRequest != nil {
			onRequest()
		}
		return err
	}
	client.AfterResponse = func(ctx context.Context, rate github.Rate, failure *github.HTTPError) error {
		return s.editGitHubBudget(ctx, key, func(b *githubBudget) error {
			now := s.Now().UTC()
			b.observeRate(now, rate)
			if failure == nil {
				return nil
			}
			retry, ok := failure.RetryAt(now)
			if !ok {
				return nil
			}
			if failure.RetryAfter == "" && (failure.Remaining == nil || *failure.Remaining > 0 || !failure.Reset.After(now)) {
				b.SecondaryFailures = min(b.SecondaryFailures+1, 5)
				backoff := min(15*time.Minute, time.Minute<<uint(b.SecondaryFailures-1))
				retry = maxTime(retry, now.Add(backoff))
			}
			if retry.After(b.RetryAt) {
				b.RetryAt, b.RetryReason = retry, failure.Error()+" rate limit reached"
			}
			return nil
		})
	}
}

func (b *githubBudget) observeRate(now time.Time, rate github.Rate) {
	if rate.Remaining == nil {
		return
	}
	if rate.Reset.After(now) {
		if b.ResetFromHeader && b.Reset.After(rate.Reset) {
			return
		}
		if !b.ResetFromHeader || rate.Reset.After(b.Reset) {
			b.Remaining = rate.Remaining
		}
		b.Reset, b.ResetFromHeader = rate.Reset, true
	} else if !b.Reset.After(now) {
		b.Reset, b.ResetFromHeader = now.Add(time.Hour), false
	}
	// Preserve the low-water mark within a reset window. Another request may
	// have already reserved a slot or returned a newer balance.
	if b.Remaining == nil || *rate.Remaining < *b.Remaining {
		b.Remaining = rate.Remaining
	}
}

func (b *githubBudget) pause(now time.Time, limit int) *githubPause {
	if b.RetryAt.After(now) {
		return &githubPause{b.RetryAt, b.RetryReason}
	}
	if !b.Reset.After(now) {
		b.Remaining = nil
	}
	if b.Remaining != nil && *b.Remaining <= githubRateReserve {
		return &githubPause{b.Reset, "request budget reached (GitHub reserve)"}
	}
	count := 0
	oldest := now
	for minute, n := range b.Minutes {
		start := time.Unix(minute, 0).UTC()
		if !start.Add(61 * time.Minute).After(now) {
			delete(b.Minutes, minute)
			continue
		}
		count += n
		if start.Before(oldest) {
			oldest = start
		}
	}
	if count >= limit {
		return &githubPause{oldest.Add(61 * time.Minute), "request budget reached"}
	}
	return nil
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
