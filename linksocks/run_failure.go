package linksocks

import (
	"context"
	"errors"
	"sync"
	"time"
)

// runFailure retains the first terminal error and broadcasts it to all waiters.
type runFailure struct {
	once sync.Once
	done chan struct{}
	err  error
}

func newRunFailure() runFailure {
	return runFailure{done: make(chan struct{})}
}

func (f *runFailure) record(err error) bool {
	if err == nil {
		return false
	}
	first := false
	f.once.Do(func() {
		f.err = err
		if f.done != nil {
			close(f.done)
		}
		first = true
	})
	return first
}

func (f *runFailure) current() error {
	select {
	case <-f.done:
		return f.err
	default:
		return nil
	}
}

func (f *runFailure) wait(ctx context.Context, timeout time.Duration, ready <-chan struct{}, timeoutMessage string) error {
	if err := f.current(); err != nil {
		return err
	}
	var deadline <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		deadline = timer.C
	}
	select {
	case <-f.done:
		return f.err
	case <-ready:
		if err := f.current(); err != nil {
			return err
		}
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	case <-deadline:
		if err := f.current(); err != nil {
			return err
		}
		return errors.New(timeoutMessage)
	}
}
