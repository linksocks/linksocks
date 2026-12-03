package linksocks

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/quic-go/quic-go"
	"github.com/rs/zerolog"
)

func TestDirectQUICChannelCloseDoesNotRemoveReplacement(t *testing.T) {
	channelID := uuid.New()
	plane := &DirectQUICDataPlane{channels: make(map[uuid.UUID]*directQUICChannel)}
	stale := newDirectQUICChannel(plane, channelID, nil, zerolog.Nop())
	current := newDirectQUICChannel(plane, channelID, nil, zerolog.Nop())
	plane.channels[channelID] = current

	if err := stale.Close(); err != nil {
		t.Fatalf("close stale channel: %v", err)
	}
	if got := plane.channels[channelID]; got != current {
		t.Fatal("closing a stale or rejected channel removed the currently registered channel")
	}
}

func TestDirectQUICOpenChannelReservesIDWhileOpening(t *testing.T) {
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()

	planeCtx, planeCancel := context.WithCancel(context.Background())
	defer planeCancel()
	plane := &DirectQUICDataPlane{
		ctx:      planeCtx,
		cancel:   planeCancel,
		channels: make(map[uuid.UUID]*directQUICChannel),
		openStream: func(ctx context.Context) (*quic.Stream, error) {
			entered <- struct{}{}
			select {
			case <-release:
				return nil, errors.New("test stream open interrupted")
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}
	request := ConnectMessage{Protocol: "tcp", ChannelID: uuid.New()}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	firstDone := make(chan error, 1)
	go func() {
		_, err := plane.OpenChannel(ctx, request)
		firstDone <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first channel did not reach stream opening")
	}

	secondDone := make(chan error, 1)
	go func() {
		_, err := plane.OpenChannel(ctx, request)
		secondDone <- err
	}()
	select {
	case <-entered:
		t.Fatal("a second stream was opened for a channel ID that is already being opened")
	case err := <-secondDone:
		if err == nil || err.Error() != "direct quic dataplane: channel already exists" {
			t.Fatalf("second OpenChannel error = %v, want duplicate channel error", err)
		}
	case <-ctx.Done():
		t.Fatal("second OpenChannel did not reject the duplicate while the first was opening")
	}

	close(release)
	select {
	case <-firstDone:
	case <-ctx.Done():
		t.Fatal("first OpenChannel did not finish after releasing the stream opener")
	}
}

func TestDirectQUICPlaneCloseUnblocksPendingOpen(t *testing.T) {
	planeCtx, planeCancel := context.WithCancel(context.Background())
	defer planeCancel()
	entered := make(chan struct{})
	callerCtx, callerCancel := context.WithCancel(context.Background())
	defer callerCancel()

	plane := &DirectQUICDataPlane{
		ctx:      planeCtx,
		cancel:   planeCancel,
		channels: make(map[uuid.UUID]*directQUICChannel),
		openStream: func(ctx context.Context) (*quic.Stream, error) {
			close(entered)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	done := make(chan error, 1)
	go func() {
		_, err := plane.OpenChannel(callerCtx, ConnectMessage{Protocol: "tcp", ChannelID: uuid.New()})
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("OpenChannel did not begin opening a stream")
	}

	started := time.Now()
	if err := plane.Close(); err != nil {
		t.Fatalf("close data plane: %v", err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("OpenChannel error after plane close = %v, want context cancellation", err)
		}
		if time.Since(started) > 250*time.Millisecond {
			t.Fatalf("OpenChannel took too long to stop after plane close: %v", time.Since(started))
		}
	case <-time.After(100 * time.Millisecond):
		callerCancel()
		<-done
		t.Fatal("closing the data plane did not unblock an in-flight OpenChannel")
	}
}

func TestDirectQUICWriterContextCancelsPendingOpen(t *testing.T) {
	planeCtx, planeCancel := context.WithCancel(context.Background())
	defer planeCancel()
	writerCtx, cancelWriter := context.WithCancel(context.Background())
	defer cancelWriter()
	entered := make(chan struct{})

	plane := &DirectQUICDataPlane{
		ctx:      planeCtx,
		cancel:   planeCancel,
		channels: make(map[uuid.UUID]*directQUICChannel),
		openStream: func(ctx context.Context) (*quic.Stream, error) {
			close(entered)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	writer := newDirectQUICDialWriter(writerCtx, nil, plane, "test")
	done := make(chan error, 1)
	go func() {
		_, _, err := writer.getOrOpenChannel(ConnectMessage{Protocol: "tcp", ChannelID: uuid.New()})
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("direct writer did not begin opening a channel")
	}

	cancelWriter()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("channel open error after writer cancellation = %v, want context cancellation", err)
		}
	case <-time.After(100 * time.Millisecond):
		_ = plane.Close()
		<-done
		t.Fatal("cancelling the direct writer did not unblock its pending channel open")
	}
}

func TestForceCloseDirectQUICIfCurrentPreservesReplacement(t *testing.T) {
	expected := &DirectQUICManager{closed: true}
	replacement := &DirectQUICManager{}
	client := &LinkSocksClient{
		directQUICManager: replacement,
		quicNotifyCh:      make(chan struct{}, 1),
	}

	if client.forceCloseDirectQUICIfCurrent(expected) {
		t.Fatal("stale manager cleanup unexpectedly detached the replacement")
	}
	client.directQUICMu.Lock()
	current := client.directQUICManager
	client.directQUICMu.Unlock()
	if current != replacement {
		t.Fatal("stale manager cleanup cleared the replacement manager")
	}
	replacement.mu.Lock()
	closed := replacement.closed
	replacement.mu.Unlock()
	if closed {
		t.Fatal("stale manager cleanup closed the replacement manager")
	}

	if !client.forceCloseDirectQUICIfCurrent(replacement) {
		t.Fatal("current manager cleanup was rejected")
	}
	client.directQUICMu.Lock()
	current = client.directQUICManager
	client.directQUICMu.Unlock()
	if current != nil {
		t.Fatal("current manager cleanup did not clear the manager")
	}
}
