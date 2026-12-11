package linksocks

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
)

type channelPath string

type fallbackWriterProvider interface {
	Fallback() MessageWriter
}

// relayFallbackRefuser marks a transport that must not be replaced by the
// plaintext relay writer when it fails. A protocol V2 direct channel reserves
// the relay writer for fresh channels that run the Noise handshake; resuming an
// existing one there would move its payload out of the end-to-end encryption.
type relayFallbackRefuser interface {
	RefuseRelayFallback() bool
}

const (
	channelPathRelay  channelPath = "relay"
	channelPathDirect channelPath = "direct"
)

type logicalChannel struct {
	id       uuid.UUID
	protocol string

	mu               sync.Mutex
	writeMu          sync.Mutex
	pendingReserveMu sync.Mutex
	receiveMu        sync.Mutex
	path             channelPath
	writer           MessageWriter
	fallback         MessageWriter
	request          ConnectMessage
	resumeOwner      bool
	migration        bool
	sequence         uint64
	received         uint64
	pending          map[uint64]DataMessage
	pendingBytes     int
	pendingSpace     chan struct{}
	closed           bool
	// writerGen counts writer switches, flushedGen records the generation the
	// pending buffer was last replayed for. A write that finds the writer
	// changed replays pending data before sending anything new, so data left
	// behind by the switch is never overtaken by data sent after it: the peer
	// drops out-of-order sequences.
	writerGen            uint64
	flushedGen           uint64
	flushedSequence      uint64
	acknowledgedSequence uint64

	// resumeFn re-establishes the channel on the relay after its transport
	// failed. Only the entry side sets it; the peer waits for the entry side's
	// resume.
	resumeFn func() error
	// resumeWait is closed when the writer changes or the channel closes, so a
	// failed write can wait for the peer's resume instead of failing the
	// connection.
	resumeWait chan struct{}
	// resumeGrace bounds how long a failed write waits for the writer change.
	resumeGrace time.Duration
	// suspendSince records when the transport link first failed; zero means
	// the link is healthy. Writes retry within the grace window.
	suspendSince time.Time
}

// channelResumeGrace is the fallback wait for a peer-driven resume when the
// relay does not configure a transport grace.
const channelResumeGrace = 10 * time.Second

func newLogicalChannel(id uuid.UUID, protocol string, writer MessageWriter, fallback MessageWriter, path channelPath) *logicalChannel {
	return &logicalChannel{
		id: id, protocol: protocol, writer: writer, fallback: fallback, path: path,
		pending: make(map[uint64]DataMessage), pendingSpace: make(chan struct{}),
	}
}

func (c *logicalChannel) WriteMessage(msg BaseMessage) error {
	if msg == nil {
		return errors.New("logical channel: nil message")
	}

	prepared, w, migration, reserved, err := c.prepareWrite(msg)
	if err != nil {
		return err
	}
	if reserved {
		defer c.pendingReserveMu.Unlock()
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	if w == nil {
		return errors.New("logical channel: no active writer")
	}
	_, isAck := prepared.(ChannelDataAckMessage)
	if !isAck {
		if err := c.flushPending(migration); err != nil {
			return c.recoverWrite(w, prepared, migration, err)
		}
	}
	if data, ok := prepared.(DataMessage); ok && migration && c.wasFlushedOrAcknowledged(data.Sequence) {
		c.resume()
		return nil
	}
	if err := w.WriteMessage(prepared); err != nil {
		if _, isControl := prepared.(ChannelMigrateMessage); isControl || isAck {
			return err
		}
		return c.recoverWrite(w, prepared, migration, err)
	}
	if !isAck {
		if err := c.flushPending(migration); err != nil {
			return c.recoverWrite(c.currentWriter(), prepared, migration, err)
		}
	}
	c.resume()
	return nil
}

// prepareWrite reserves channel write order. Data writers wait for replay
// capacity without holding either channel lock, allowing acknowledgements and
// transport switches to make progress while the pending window is full.
func (c *logicalChannel) prepareWrite(msg BaseMessage) (BaseMessage, MessageWriter, bool, bool, error) {
	data, isData := msg.(DataMessage)
	if !isData {
		_, isAck := msg.(ChannelDataAckMessage)
		if !isAck {
			c.pendingReserveMu.Lock()
		}
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			if !isAck {
				c.pendingReserveMu.Unlock()
			}
			return nil, nil, false, false, errors.New("logical channel: closed")
		}
		if c.writer == nil {
			migration := c.migration
			c.mu.Unlock()
			if !isAck {
				c.pendingReserveMu.Unlock()
			}
			return nil, nil, migration, false, errors.New("logical channel: no active writer")
		}
		writer, migration := c.writer, c.migration
		c.mu.Unlock()
		return msg, writer, migration, !isAck, nil
	}
	if len(data.Data) > MaxChannelDataSize {
		return nil, nil, false, false, fmt.Errorf("channel payload exceeds %d bytes", MaxChannelDataSize)
	}

	timeout := channelQueueBackpressureTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, nil, false, false, errors.New("logical channel: closed")
		}
		if c.writer == nil {
			migration := c.migration
			c.mu.Unlock()
			return nil, nil, migration, false, errors.New("logical channel: no active writer")
		}
		if c.migration && (len(c.pending) >= maxPendingReplayMessages ||
			len(data.Data) > maxPendingReplayBytes-c.pendingBytes) {
			wait := c.pendingSpace
			if wait == nil {
				wait = make(chan struct{})
				c.pendingSpace = wait
			}
			c.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-timer.C:
				return nil, nil, true, false, fmt.Errorf(
					"%w: pending data exceeded %d bytes or %d messages",
					errChannelPendingBackpressure, maxPendingReplayBytes, maxPendingReplayMessages,
				)
			}
		}
		c.mu.Unlock()

		c.pendingReserveMu.Lock()
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			c.pendingReserveMu.Unlock()
			return nil, nil, false, false, errors.New("logical channel: closed")
		}
		if c.writer == nil {
			migration := c.migration
			c.mu.Unlock()
			c.pendingReserveMu.Unlock()
			return nil, nil, migration, false, errors.New("logical channel: no active writer")
		}
		if c.migration && (len(c.pending) >= maxPendingReplayMessages ||
			len(data.Data) > maxPendingReplayBytes-c.pendingBytes) {
			wait := c.pendingSpace
			if wait == nil {
				wait = make(chan struct{})
				c.pendingSpace = wait
			}
			c.mu.Unlock()
			c.pendingReserveMu.Unlock()
			select {
			case <-wait:
				continue
			case <-timer.C:
				return nil, nil, true, false, fmt.Errorf(
					"%w: pending data exceeded %d bytes or %d messages",
					errChannelPendingBackpressure, maxPendingReplayBytes, maxPendingReplayMessages,
				)
			}
		}
		if !c.migration {
			writer := c.writer
			c.mu.Unlock()
			return msg, writer, false, true, nil
		}
		if data.ChannelID == uuid.Nil {
			data.ChannelID = c.id
		}
		c.sequence++
		data.Sequence = c.sequence
		data.Data = bytes.Clone(data.Data)
		c.pending[data.Sequence] = data
		c.pendingBytes += len(data.Data)
		writer := c.writer
		c.mu.Unlock()
		return data, writer, true, true, nil
	}
}

// flushPending replays unacknowledged data when the writer changed since the
// last flush. Caller holds writeMu.
func (c *logicalChannel) flushPending(migration bool) error {
	if !migration {
		return nil
	}
	c.mu.Lock()
	stale := c.writerGen != c.flushedGen
	c.mu.Unlock()
	if !stale {
		return nil
	}
	return c.replayPendingLocked()
}

// errRelayResumeRefused marks a final refusal to move a channel's payload to
// the relay. Unlike a transport failure it must not be retried inside the
// transport grace: no retry can make the relay an acceptable transport for a
// client that excluded it.
var errRelayResumeRefused = errors.New("relay resume refused")

// recoverWrite handles a write that failed. Writers that may hand their payload
// to the plaintext relay keep the V1 fallback; the sealed direct writers
// re-establish the channel through a fresh end-to-end session instead, so the
// payload never leaves the encryption.
func (c *logicalChannel) recoverWrite(failed MessageWriter, msg BaseMessage, migration bool, cause error) error {
	if w, ok := failed.(*directQUICChannelWriter); ok && w.relayResumeDisabled() {
		return errRelayResumeRefused
	}
	refuser, refuses := failed.(relayFallbackRefuser)
	if !refuses || !refuser.RefuseRelayFallback() {
		if err := c.switchToFallbackLocked(failed, "write failure"); err != nil {
			return &transportDownError{cause: err}
		}
		if err := c.flushPending(migration); err != nil {
			return &transportDownError{cause: err}
		}
		if data, ok := msg.(DataMessage); ok && migration && data.Sequence != 0 {
			return nil
		}
		return c.writeRecovered(msg)
	}

	if err := c.ensureSealedWriter(failed, cause); err != nil {
		if errors.Is(err, errRelayResumeRefused) {
			return err
		}
		return &transportDownError{cause: err}
	}
	// Flush pending data only when the resume path has not already done so.
	c.mu.Lock()
	needsReplay := c.flushedGen != c.writerGen
	c.mu.Unlock()
	if needsReplay {
		if err := c.replayPendingLocked(); err != nil {
			return &transportDownError{cause: err}
		}
	}
	if data, ok := msg.(DataMessage); ok && migration && data.Sequence != 0 {
		return nil
	}
	return c.writeRecovered(msg)
}

func (c *logicalChannel) writeRecovered(msg BaseMessage) error {
	writer := c.currentWriter()
	if writer == nil {
		return &transportDownError{cause: errors.New("logical channel: no active writer")}
	}
	if err := writer.WriteMessage(msg); err != nil {
		return &transportDownError{cause: err}
	}
	return nil
}

// ensureSealedWriter makes sure the channel has a writer other than the one
// that just failed. The entry side runs the resume handshake itself; the peer
// waits for the entry side's resume to install the new writer.
func (c *logicalChannel) ensureSealedWriter(failed MessageWriter, cause error) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errors.New("logical channel: closed")
	}
	if c.writer != failed {
		c.mu.Unlock()
		return nil
	}
	fn := c.resumeFn
	grace := c.resumeGrace
	c.mu.Unlock()

	if fn != nil {
		if err := fn(); err != nil {
			return fmt.Errorf("resume channel on relay: %w", err)
		}
		return nil
	}

	if grace <= 0 {
		grace = channelResumeGrace
	}
	deadline := time.Now().Add(grace)
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return errors.New("logical channel: closed")
		}
		if c.writer != failed {
			c.mu.Unlock()
			return nil
		}
		wait := c.resumeWait
		if wait == nil {
			wait = make(chan struct{})
			c.resumeWait = wait
		}
		c.mu.Unlock()

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("no relay resume within %s: %w", grace, cause)
		}
		timer := time.NewTimer(remaining)
		select {
		case <-wait:
			timer.Stop()
		case <-timer.C:
			return fmt.Errorf("no relay resume within %s: %w", grace, cause)
		}
	}
}

func (c *logicalChannel) setResumeFn(fn func() error) {
	c.mu.Lock()
	c.resumeFn = fn
	c.mu.Unlock()
}

// wakeResumeWaitersLocked releases writers blocked on a failed transport.
// Caller holds mu.
func (c *logicalChannel) wakeResumeWaitersLocked() {
	if c.resumeWait != nil {
		close(c.resumeWait)
		c.resumeWait = nil
	}
}

func (c *logicalChannel) Label() string {
	c.mu.Lock()
	path := c.path
	c.mu.Unlock()
	return fmt.Sprintf("channel/%s/%s", c.id, path)
}

func (c *logicalChannel) Switch(writer MessageWriter, path channelPath) error {
	if writer == nil {
		return errors.New("logical channel: nil writer")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errors.New("logical channel: closed")
	}
	c.writer = writer
	c.path = path
	c.writerGen++
	c.flushedSequence = 0
	c.wakeResumeWaitersLocked()
	return nil
}

func (c *logicalChannel) currentWriter() MessageWriter {
	c.mu.Lock()
	w := c.writer
	c.mu.Unlock()
	return w
}

type peerCapabilitiesProvider interface {
	PeerCapabilities() uint32
}

func (c *logicalChannel) supportsTCPHalfClose() bool {
	writer := c.currentWriter()
	provider, ok := writer.(peerCapabilitiesProvider)
	return ok && provider.PeerCapabilities()&CapabilityTCPHalfClose != 0
}

func (c *logicalChannel) writerSnapshot() (MessageWriter, uint64) {
	c.mu.Lock()
	writer, generation := c.writer, c.writerGen
	c.mu.Unlock()
	return writer, generation
}

func (c *logicalChannel) isDirectRegistration(writer MessageWriter, request ConnectMessage) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.path != channelPathDirect || c.protocol != request.Protocol || c.request != request {
		return false
	}
	if c.writer == nil || writer == nil {
		return c.writer == nil && writer == nil
	}
	writerType := reflect.TypeOf(c.writer)
	return writerType == reflect.TypeOf(writer) && writerType.Comparable() && c.writer == writer
}

func (c *logicalChannel) closeIfGeneration(generation uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.writerGen != generation {
		return false
	}
	if !c.closed {
		c.closed = true
		c.writer = nil
		c.pending = make(map[uint64]DataMessage)
		c.pendingBytes = 0
		c.signalPendingSpaceLocked()
		c.wakeResumeWaitersLocked()
	}
	return true
}

func (c *logicalChannel) switchToFallback(reason string) error {
	return c.switchToFallbackForWriter(nil, reason)
}

func (c *logicalChannel) switchToFallbackForWriter(expected MessageWriter, reason string) error {
	c.pendingReserveMu.Lock()
	defer c.pendingReserveMu.Unlock()
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.switchToFallbackLocked(expected, reason)
}

func (c *logicalChannel) switchToFallbackLocked(expected MessageWriter, reason string) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errors.New("logical channel: closed")
	}
	if expected != nil && c.writer != expected {
		c.mu.Unlock()
		return nil
	}
	if refuser, ok := c.writer.(relayFallbackRefuser); ok && refuser.RefuseRelayFallback() {
		c.mu.Unlock()
		return errors.New("logical channel: relay fallback disabled for this transport")
	}
	if c.fallback == nil {
		c.mu.Unlock()
		return errors.New("logical channel: no relay fallback")
	}
	c.writer = c.fallback
	c.path = channelPathRelay
	c.writerGen++
	c.flushedSequence = 0
	c.wakeResumeWaitersLocked()
	fallback := c.fallback
	migration := c.migration
	c.mu.Unlock()
	if !migration {
		return nil
	}
	if err := fallback.WriteMessage(ChannelMigrateMessage{ChannelID: c.id, Reason: reason}); err != nil {
		return err
	}
	return c.replayPendingLocked()
}

func (c *logicalChannel) switchToDirect(writer MessageWriter) error {
	return c.Switch(writer, channelPathDirect)
}

func (c *logicalChannel) resumeDirect(writer MessageWriter) error {
	return c.resumeWithWriter(writer, channelPathDirect)
}

func (c *logicalChannel) resumeWithWriter(writer MessageWriter, path channelPath) error {
	if err := c.Switch(writer, path); err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	c.mu.Lock()
	needsReplay := c.flushedGen != c.writerGen
	c.mu.Unlock()
	if needsReplay {
		if err := c.replayPendingLocked(); err != nil {
			return err
		}
	}
	c.resume()
	return nil
}

func (c *logicalChannel) resumeWithWriterLocked(writer MessageWriter, path channelPath) error {
	if err := c.Switch(writer, path); err != nil {
		return err
	}
	if err := c.replayPendingLocked(); err != nil {
		return err
	}
	c.resume()
	return nil
}

func (c *logicalChannel) setRequest(request ConnectMessage) {
	c.mu.Lock()
	c.request = request
	c.mu.Unlock()
}

func (c *logicalChannel) markResumeOwner() {
	c.mu.Lock()
	c.resumeOwner = true
	c.mu.Unlock()
}

func (c *logicalChannel) enableMigration(enabled bool) {
	c.mu.Lock()
	if c.migration != enabled {
		c.migration = enabled
		c.signalPendingSpaceLocked()
	}
	c.mu.Unlock()
}

func (c *logicalChannel) signalPendingSpaceLocked() {
	if c.pendingSpace != nil {
		close(c.pendingSpace)
	}
	if c.closed {
		c.pendingSpace = nil
	} else {
		c.pendingSpace = make(chan struct{})
	}
}

func (c *logicalChannel) migrationEnabled() bool {
	c.mu.Lock()
	enabled := c.migration
	c.mu.Unlock()
	return enabled
}

func (c *logicalChannel) canResume() bool {
	c.mu.Lock()
	canResume := c.resumeOwner && c.request.ChannelID != uuid.Nil && !c.closed
	c.mu.Unlock()
	return canResume
}

func (c *logicalChannel) requestMessage() ConnectMessage {
	c.mu.Lock()
	request := c.request
	c.mu.Unlock()
	return request
}

func (c *logicalChannel) switchToRelay() error {
	_, err := c.switchToRelayFromWriter(nil)
	return err
}

func (c *logicalChannel) switchToRelayFromWriter(expected MessageWriter) (bool, error) {
	c.pendingReserveMu.Lock()
	defer c.pendingReserveMu.Unlock()
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return false, errors.New("logical channel: closed")
	}
	if expected != nil && c.writer != expected {
		c.mu.Unlock()
		return false, nil
	}
	if refuser, ok := c.writer.(relayFallbackRefuser); ok && refuser.RefuseRelayFallback() {
		c.mu.Unlock()
		return false, errors.New("logical channel: plaintext migration disabled for this transport")
	}
	fallback := c.fallback
	if fallback == nil {
		c.mu.Unlock()
		return false, errors.New("logical channel: no relay fallback")
	}
	migration := c.migration
	c.writer = fallback
	c.path = channelPathRelay
	c.writerGen++
	c.flushedSequence = 0
	c.wakeResumeWaitersLocked()
	c.mu.Unlock()

	if migration {
		if err := c.replayPendingLocked(); err != nil {
			return true, err
		}
	}
	return true, nil
}

func (c *logicalChannel) isCurrentWriter(expected MessageWriter) bool {
	c.mu.Lock()
	current := !c.closed && c.writer == expected
	c.mu.Unlock()
	return current
}

func (c *logicalChannel) acceptData(msg DataMessage) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if msg.Sequence == 0 {
		return true
	}
	if msg.Sequence <= c.received {
		return false
	}
	if msg.Sequence != c.received+1 {
		return false
	}
	c.received = msg.Sequence
	return true
}

func (c *logicalChannel) rejectData(sequence uint64) {
	if sequence == 0 {
		return
	}
	c.mu.Lock()
	if c.received == sequence {
		c.received = sequence - 1
	}
	c.mu.Unlock()
}

func (c *logicalChannel) isDuplicate(sequence uint64) bool {
	if sequence == 0 {
		return false
	}
	c.mu.Lock()
	duplicate := sequence <= c.received
	c.mu.Unlock()
	return duplicate
}
func (c *logicalChannel) acknowledge(sequence uint64) {
	c.mu.Lock()
	if msg, ok := c.pending[sequence]; ok {
		delete(c.pending, sequence)
		c.pendingBytes -= len(msg.Data)
		if c.pendingBytes < 0 {
			c.pendingBytes = 0
		}
		if sequence > c.acknowledgedSequence {
			c.acknowledgedSequence = sequence
		}
		c.signalPendingSpaceLocked()
	}
	c.mu.Unlock()
}

func (c *logicalChannel) wasFlushedOrAcknowledged(sequence uint64) bool {
	if sequence == 0 {
		return false
	}
	c.mu.Lock()
	done := c.acknowledgedSequence >= sequence ||
		(c.flushedGen == c.writerGen && c.flushedSequence >= sequence)
	c.mu.Unlock()
	return done
}

func (c *logicalChannel) pendingMessages() []DataMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	result := make([]DataMessage, 0, len(c.pending))
	for _, msg := range c.pending {
		result = append(result, msg)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Sequence < result[j].Sequence })
	return result
}

func (c *logicalChannel) acknowledgeMessage(sequence uint64) error {
	if !c.migrationEnabled() {
		return nil
	}
	return c.WriteMessage(ChannelDataAckMessage{ChannelID: c.id, Sequence: sequence})
}

// replayPending flushes unacknowledged data over the current writer. Safe to
// call from dispatcher goroutines; writers already holding writeMu use
// replayPendingLocked.
func (c *logicalChannel) replayPending() error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.replayPendingLocked()
}

// replayPendingLocked is replayPending for callers that hold writeMu, so the
// replay cannot interleave with a new write.
func (c *logicalChannel) replayPendingLocked() error {
	c.mu.Lock()
	w := c.writer
	gen := c.writerGen
	result := make([]DataMessage, 0, len(c.pending))
	for _, msg := range c.pending {
		result = append(result, msg)
	}
	c.mu.Unlock()
	if w == nil {
		return errors.New("logical channel: no active writer")
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Sequence < result[j].Sequence })
	var lastSequence uint64
	for _, msg := range result {
		if err := w.WriteMessage(msg); err != nil {
			return err
		}
		if msg.Sequence > lastSequence {
			lastSequence = msg.Sequence
		}
	}
	c.mu.Lock()
	if c.writerGen == gen {
		c.flushedGen = gen
		if lastSequence > c.flushedSequence {
			c.flushedSequence = lastSequence
		}
	}
	c.mu.Unlock()
	return nil
}

func (c *logicalChannel) Path() string {
	c.mu.Lock()
	path := c.path
	c.mu.Unlock()
	return string(path)
}

// suspend marks the transport link as down and reports whether the channel
// is still inside its grace window. Call on each failed write.
func (c *logicalChannel) suspend(grace time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if c.suspendSince.IsZero() {
		c.suspendSince = now
	}
	return now.Sub(c.suspendSince) <= grace
}

// resume clears the suspended state after a successful write.
func (c *logicalChannel) resume() {
	c.mu.Lock()
	c.suspendSince = time.Time{}
	c.mu.Unlock()
}

// suspended reports whether the transport link is currently marked down.
func (c *logicalChannel) suspended() bool {
	c.mu.Lock()
	suspended := !c.suspendSince.IsZero()
	c.mu.Unlock()
	return suspended
}

func (c *logicalChannel) Close() {
	c.mu.Lock()
	c.closed = true
	c.writer = nil
	c.pending = make(map[uint64]DataMessage)
	c.pendingBytes = 0
	if c.pendingSpace != nil {
		close(c.pendingSpace)
		c.pendingSpace = nil
	}
	c.wakeResumeWaitersLocked()
	c.mu.Unlock()
}
