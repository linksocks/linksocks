package linksocks

import (
	"context"
	"errors"
	"time"
)

const (
	maxPendingReplayBytes    = 16 * MaxChannelDataSize
	maxPendingReplayMessages = 256
)

var (
	channelQueueBackpressureTimeout  = 30 * time.Second
	sharedDispatcherBackpressureWait = 500 * time.Millisecond
	errChannelQueueBackpressure      = errors.New("channel receive queue remained full")
	errChannelQueueUnavailable       = errors.New("channel receive queue unavailable")
	errChannelPendingBackpressure    = errors.New("channel pending replay buffer remained full")
)

func enqueueChannelMessageWithTimeout(queue chan BaseMessage, msg BaseMessage, timeout time.Duration, done, shutdown <-chan struct{}) error {
	if queue == nil {
		return errChannelQueueUnavailable
	}
	if timeout <= 0 {
		timeout = channelQueueBackpressureTimeout
	}

	select {
	case <-done:
		return context.Canceled
	case <-shutdown:
		return context.Canceled
	default:
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case queue <- msg:
		return nil
	case <-done:
		return context.Canceled
	case <-shutdown:
		return context.Canceled
	case <-timer.C:
		select {
		case <-done:
			return context.Canceled
		case <-shutdown:
			return context.Canceled
		default:
		}
		select {
		case queue <- msg:
			return nil
		default:
			return errChannelQueueBackpressure
		}
	}
}

func enqueueChannelMessage(queue chan BaseMessage, msg BaseMessage, done, shutdown <-chan struct{}) error {
	return enqueueChannelMessageWithTimeout(queue, msg, channelQueueBackpressureTimeout, done, shutdown)
}

func newOrphanData() *orphanData {
	return &orphanData{
		queue: make(chan BaseMessage, orphanDataQueueSize),
		done:  make(chan struct{}),
		space: make(chan struct{}),
		wake:  make(chan struct{}, 1),
	}
}

func (od *orphanData) initializeLocked() {
	if od.done == nil {
		od.done = make(chan struct{})
	}
	if od.space == nil {
		od.space = make(chan struct{})
	}
	if od.wake == nil {
		od.wake = make(chan struct{}, 1)
	}
}

func (od *orphanData) enqueue(msg BaseMessage, shutdown <-chan struct{}) error {
	return od.enqueueWithTimeout(msg, shutdown, channelQueueBackpressureTimeout)
}

func (od *orphanData) enqueueWithTimeout(msg BaseMessage, shutdown <-chan struct{}, timeout time.Duration) error {
	if od == nil || od.queue == nil {
		return errChannelQueueUnavailable
	}
	if timeout <= 0 {
		timeout = channelQueueBackpressureTimeout
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		od.sendMu.Lock()
		od.initializeLocked()
		if od.closed {
			od.sendMu.Unlock()
			return context.Canceled
		}
		select {
		case <-shutdown:
			od.sendMu.Unlock()
			return context.Canceled
		default:
		}
		select {
		case od.queue <- msg:
			od.sendMu.Unlock()
			return nil
		default:
		}
		space := od.space
		done := od.done
		od.sendMu.Unlock()

		select {
		case <-space:
			continue
		case <-done:
			return context.Canceled
		case <-shutdown:
			return context.Canceled
		case <-timer.C:
			od.sendMu.Lock()
			if od.closed {
				od.sendMu.Unlock()
				return context.Canceled
			}
			select {
			case <-shutdown:
				od.sendMu.Unlock()
				return context.Canceled
			default:
			}
			select {
			case od.queue <- msg:
				od.sendMu.Unlock()
				return nil
			default:
				od.sendMu.Unlock()
				return errChannelQueueBackpressure
			}
		}
	}
}
func (od *orphanData) notifySpace() {
	if od == nil {
		return
	}
	od.sendMu.Lock()
	od.initializeLocked()
	od.notifySpaceLocked()
	od.sendMu.Unlock()
}

func (od *orphanData) notifySpaceLocked() {
	od.initializeLocked()
	if od.closed {
		return
	}
	close(od.space)
	od.space = make(chan struct{})
}

func (od *orphanData) close() {
	if od == nil {
		return
	}
	od.closeOnce.Do(func() {
		od.sendMu.Lock()
		od.initializeLocked()
		if !od.closed {
			od.closed = true
			close(od.done)
			close(od.space)
		}
		od.sendMu.Unlock()
		if od.timer != nil {
			od.timer.Stop()
		}
	})
}
