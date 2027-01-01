package wsev

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	HeapRemoved    int32 = -1
	HeapUnassigned int32 = -2
)

// Listener-goroutine-only flags (Conn.loopFlags).
const (
	loopUpgraded uint8 = 1 << iota
	loopEpollOut
	loopInDelayed
	loopClosed
	loopDisconnectOnDrain
)

// outMu-guarded outbound staging flags (Conn.outFlags).
const (
	outQueued uint8 = 1 << iota
	outDeferred
	outCloseNotified
	outClosing
	outClosed
	outHardClose
	outDisconnectAfterFlush
	outFlushImmediate
)

// Lock-free atomic state flags (Conn.state).
const (
	stateHasReadBuf uint32 = 1 << iota
	stateClosing
	stateClosed
	stateDisconnecting
	stateOutFull
)

var (
	ErrWriteBufferFull = errors.New("write buffer full")
)

// holds a reader, control frame and message buffer
type rbuf struct {
	h       header
	b       *circbuf
	f       [125]byte
	flen    int
	m       []byte
	initCap int
	maxCap  int
}

func (r *rbuf) resetControl() {
	r.flen = 0
}

func (r *rbuf) resetMessage() {
	if r.maxCap > 0 && cap(r.m) > r.maxCap {
		r.m = make([]byte, 0, r.initCap)
	} else {
		r.m = r.m[:0]
	}
}

func (r *rbuf) growMessage(n int) []byte {
	oldLen := len(r.m)
	needed := oldLen + n
	if needed > cap(r.m) {
		newCap := cap(r.m) * 2
		if newCap < needed {
			newCap = needed
		}
		next := make([]byte, needed, newCap)
		copy(next, r.m)
		r.m = next
		return r.m[oldLen:needed]
	}
	r.m = r.m[:needed]
	return r.m[oldLen:needed]
}

// outbuf holds framed outbound bytes for non-blocking socket writes.
type outbuf struct {
	b       []byte
	off     int
	initCap int
	maxCap  int
}

func (o *outbuf) len() int {
	return len(o.b) - o.off
}

func (o *outbuf) bytes() []byte {
	return o.b[o.off:]
}

func (o *outbuf) advance(n int) {
	o.off += n
	if o.off >= len(o.b) {
		o.b = o.b[:0]
		o.off = 0
	}
}

func (o *outbuf) reset() {
	if o.maxCap > 0 && cap(o.b) > o.maxCap {
		o.b = make([]byte, 0, o.initCap)
	} else {
		o.b = o.b[:0]
	}
	o.off = 0
}

func (o *outbuf) ensure(n int) {
	if cap(o.b)-len(o.b) >= n {
		return
	}
	needed := len(o.b) + n
	newCap := cap(o.b) * 2
	if newCap < needed {
		newCap = needed
	}
	next := make([]byte, len(o.b), newCap)
	copy(next, o.b)
	o.b = next
}

func (o *outbuf) appendFrame(op opCode, payload []byte) {
	var hdr [maxHeaderSize]byte
	hn, _ := encodeHeader(hdr[:], header{
		OpCode: op,
		Fin:    true,
		Length: int64(len(payload)),
	})
	o.ensure(hn + len(payload))
	o.b = append(o.b, hdr[:hn]...)
	o.b = append(o.b, payload...)
}

func (o *outbuf) appendStringFrame(op opCode, payload string) {
	var hdr [maxHeaderSize]byte
	hn, _ := encodeHeader(hdr[:], header{
		OpCode: op,
		Fin:    true,
		Length: int64(len(payload)),
	})
	o.ensure(hn + len(payload))
	o.b = append(o.b, hdr[:hn]...)
	o.b = append(o.b, payload...)
}

func (o *outbuf) appendCloseFrame(status CloseStatus, reason string) {
	var hdr [maxHeaderSize]byte
	hn, _ := encodeHeader(hdr[:], header{
		OpCode: opClose,
		Fin:    true,
		Length: int64(len(reason) + 2),
	})
	o.ensure(hn + 2 + len(reason))
	o.b = append(o.b, hdr[:hn]...)
	var code [2]byte
	binary.BigEndian.PutUint16(code[:], uint16(status))
	o.b = append(o.b, code[:]...)
	o.b = append(o.b, reason...)
}

func (o *outbuf) appendRaw(b []byte) {
	o.ensure(len(b))
	o.b = append(o.b, b...)
}

type connValue struct {
	v any
}

// Conn represents a WebSocket connection owned by a single listener event loop.
// Write, WriteText, Close, CloseWith, CloseImmediatelyWith, Get, and Set are
// safe to call concurrently from any goroutine; all socket I/O and handler
// callbacks run exclusively on the owning listener goroutine.
type Conn struct {
	// Immutable after registration:
	listener      *listener
	remoteAddr    net.Addr
	xforwardedfor *string

	// User-defined value (concurrently safe):
	value atomic.Value

	// Listener-goroutine-only state (no locks or atomics):
	readbuf              *rbuf
	flushing             *outbuf
	disconnectOnDrainErr error
	lastActivity         int64
	flushAt              int64
	writeBlockedAt       int64

	// Outbound staging state (guarded by outMu):
	out      *outbuf
	closeErr error
	outMu    sync.Mutex

	// Packed integer and bitmask fields:
	fd              int32         // immutable socket fd
	heapindex       int32         // listener-only idle heap index
	writeBlockedIdx int32         // listener-only writeBlocked slice index
	state           atomic.Uint32 // lock-free atomic flags (state*)
	loopFlags       uint8         // listener-only flags (loop*)
	continuation    opCode        // listener-only fragmented opcode
	outFlags        uint8         // outMu-guarded flags (out*)
}

func newConn(fd int, l *listener, remoteAddr net.Addr) *Conn {
	return &Conn{
		listener:        l,
		remoteAddr:      remoteAddr,
		fd:              int32(fd),
		heapindex:       HeapUnassigned,
		writeBlockedIdx: -1,
	}
}

// ListenerID returns the index of the listener goroutine that owns this connection.
func (c *Conn) ListenerID() int {
	if c.listener == nil {
		return -1
	}
	return c.listener.id
}

// LocalAddr returns the local network address of the connection.
func (c *Conn) LocalAddr() net.Addr {
	if c.listener == nil {
		return nil
	}
	return c.listener.localAddr
}

// RemoteAddr returns the remote network address of the connection.
func (c *Conn) RemoteAddr() net.Addr {
	return c.remoteAddr
}

// Write queues a binary WebSocket frame to be flushed by the owning listener.
func (c *Conn) Write(b []byte) (int, error) {
	if c.state.Load()&stateClosing != 0 {
		return 0, ErrConnectionAlreadyClosed
	}

	c.outMu.Lock()
	if c.outFlags&(outClosing|outClosed) != 0 {
		c.outMu.Unlock()
		return 0, ErrConnectionAlreadyClosed
	}

	maxPending := c.maxPending()
	frameLen := frameEncodedSize(len(b))
	if c.out != nil && c.out.len() > 0 && maxPending > 0 && c.out.len()+frameLen > maxPending {
		c.overflowLocked()
		return 0, ErrWriteBufferFull
	}

	if c.out == nil {
		c.out = c.acquireOutBuf()
	}
	c.out.appendFrame(opBinary, b)
	if c.out.len() >= c.writeBufSize() && c.state.Load()&stateOutFull == 0 {
		c.state.Or(stateOutFull)
	}
	needNotify := c.markNotifyLocked()
	c.outMu.Unlock()

	if needNotify && c.listener != nil {
		c.listener.notifyWrite(c)
	}

	return len(b), nil
}

// WriteText queues a text WebSocket frame to be flushed by the owning listener.
func (c *Conn) WriteText(s string) (int, error) {
	if c.state.Load()&stateClosing != 0 {
		return 0, ErrConnectionAlreadyClosed
	}

	c.outMu.Lock()
	if c.outFlags&(outClosing|outClosed) != 0 {
		c.outMu.Unlock()
		return 0, ErrConnectionAlreadyClosed
	}

	maxPending := c.maxPending()
	frameLen := frameEncodedSize(len(s))
	if c.out != nil && c.out.len() > 0 && maxPending > 0 && c.out.len()+frameLen > maxPending {
		c.overflowLocked()
		return 0, ErrWriteBufferFull
	}

	if c.out == nil {
		c.out = c.acquireOutBuf()
	}
	c.out.appendStringFrame(opText, s)
	if c.out.len() >= c.writeBufSize() && c.state.Load()&stateOutFull == 0 {
		c.state.Or(stateOutFull)
	}
	needNotify := c.markNotifyLocked()
	c.outMu.Unlock()

	if needNotify && c.listener != nil {
		c.listener.notifyWrite(c)
	}

	return len(s), nil
}

// writeRaw queues raw bytes directly onto the connection without WebSocket framing.
func (c *Conn) writeRaw(b []byte) (int, error) {
	if c.state.Load()&stateClosed != 0 {
		return 0, ErrConnectionAlreadyClosed
	}

	c.outMu.Lock()
	if c.outFlags&outClosed != 0 {
		c.outMu.Unlock()
		return 0, ErrConnectionAlreadyClosed
	}

	if c.out == nil {
		c.out = c.acquireOutBuf()
	}
	c.out.appendRaw(b)
	c.outFlags |= outFlushImmediate
	needNotify := c.outFlags&outQueued == 0
	c.outFlags |= outQueued
	c.outMu.Unlock()

	if needNotify && c.listener != nil {
		c.listener.notifyWrite(c)
	}

	return len(b), nil
}

// writeControl queues a WebSocket control frame (such as Pong) to be flushed immediately.
func (c *Conn) writeControl(op opCode, payload []byte) error {
	c.outMu.Lock()
	if c.outFlags&(outClosing|outClosed) != 0 {
		c.outMu.Unlock()
		return ErrConnectionAlreadyClosed
	}

	if c.out == nil {
		c.out = c.acquireOutBuf()
	}
	c.out.appendFrame(op, payload)
	c.outFlags |= outFlushImmediate
	needNotify := c.outFlags&outQueued == 0
	c.outFlags |= outQueued
	c.outMu.Unlock()

	if needNotify && c.listener != nil {
		c.listener.notifyWrite(c)
	}

	return nil
}

// CloseWith writes all existing buffered state and sends a close frame to the connection.
// If disconnect is true, the underlying socket will be shut down and disconnected once
// the close frame is flushed.
func (c *Conn) CloseWith(status CloseStatus, reason string, disconnect bool) error {
	return c.closeWith(status, reason, disconnect, nil)
}

// CloseImmediatelyWith flushes any buffered state and sends a close frame immediately.
// If disconnect is true, the underlying socket will be shut down and disconnected once
// the close frame is flushed.
func (c *Conn) CloseImmediatelyWith(status CloseStatus, reason string, disconnect bool) error {
	return c.closeWith(status, reason, disconnect, nil)
}

func (c *Conn) closeWith(status CloseStatus, reason string, disconnect bool, derr error) error {
	reason = truncateCloseReason(reason)

	c.outMu.Lock()
	if c.outFlags&(outClosing|outClosed) != 0 {
		c.outMu.Unlock()
		return ErrConnectionAlreadyClosed
	}

	c.outFlags |= outClosing | outFlushImmediate
	if c.out == nil {
		c.out = c.acquireOutBuf()
	}
	c.out.appendCloseFrame(status, reason)

	var stateBits uint32 = stateClosing
	if disconnect {
		c.outFlags |= outDisconnectAfterFlush
		c.closeErr = derr
		stateBits |= stateDisconnecting
	}
	c.state.Or(stateBits)

	needNotify := c.outFlags&outQueued == 0
	c.outFlags |= outQueued
	c.outMu.Unlock()

	if needNotify && c.listener != nil {
		c.listener.notifyWrite(c)
	}

	return nil
}

// Close immediately schedules teardown of the connection on its owning listener,
// discarding any unsent buffered data.
func (c *Conn) Close() error {
	c.outMu.Lock()
	if c.outFlags&outClosed != 0 {
		c.outMu.Unlock()
		return nil
	}

	needNotify := c.outFlags&outCloseNotified == 0
	c.outFlags |= outClosing | outClosed | outHardClose | outCloseNotified | outQueued
	c.state.Or(stateClosing | stateClosed | stateDisconnecting)
	c.discardOutLocked()
	c.outMu.Unlock()

	if needNotify && c.listener != nil {
		c.listener.notifyWrite(c)
	}

	return nil
}

func (c *Conn) overflowLocked() {
	needNotify := c.outFlags&outCloseNotified == 0
	c.outFlags |= outClosing | outClosed | outHardClose | outCloseNotified | outQueued
	c.closeErr = ErrWriteBufferFull
	c.state.Or(stateClosing | stateClosed | stateDisconnecting)
	c.discardOutLocked()
	c.outMu.Unlock()

	if needNotify && c.listener != nil {
		c.listener.notifyWrite(c)
	}
}

func (c *Conn) markNotifyLocked() bool {
	if c.outFlags&outQueued != 0 {
		return false
	}
	if c.outFlags&outDeferred != 0 && c.out != nil && c.out.len() < c.writeBufSize() {
		return false
	}
	c.outFlags |= outQueued
	return true
}

func (c *Conn) writeBufSize() int {
	if c.listener != nil {
		return c.listener.writebufsize
	}
	return DefaultBufferSize
}

func (c *Conn) maxPending() int {
	if c.listener != nil {
		return c.listener.maxPending
	}
	return 0
}

func frameEncodedSize(payloadLen int) int {
	switch {
	case payloadLen <= int(len7Max):
		return 2 + payloadLen
	case payloadLen <= int(len16Max):
		return 4 + payloadLen
	default:
		return 10 + payloadLen
	}
}

func truncateCloseReason(reason string) string {
	const maxCloseReason = 123
	if len(reason) <= maxCloseReason {
		return reason
	}

	n := maxCloseReason
	for n > 0 && !utf8.RuneStart(reason[n]) {
		n--
	}

	return reason[:n]
}

// Get gets a user specified value.
func (c *Conn) Get() any {
	if v := c.value.Load(); v != nil {
		return v.(connValue).v
	}
	return nil
}

// Set sets a user specified value.
func (c *Conn) Set(value any) {
	c.value.Store(connValue{v: value})
}

// XForwardedFor returns the value for X-Forwarded-For from the initial requests header
func (c *Conn) XForwardedFor() string {
	if c.xforwardedfor == nil {
		return ""
	}
	return *c.xforwardedfor
}

// buffer performs a single non-blocking read from the connection fd into the circular read buffer.
// Called exclusively on the owning listener goroutine.
func (c *Conn) buffer() error {
	if c.loopFlags&loopClosed != 0 {
		return ErrConnectionAlreadyClosed
	}

	buf := c.acquireReadBuffer()

	if buf.b.full() {
		return bufio.ErrBufferFull
	}

	for {
		n, err := unix.Read(int(c.fd), buf.b.next())
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			return err
		}

		if n < 1 {
			return io.EOF
		}

		return buf.b.advanceWrite(n)
	}
}

// writeHandshake attempts an immediate non-blocking write of an HTTP upgrade response.
// If the kernel send buffer accepts a partial write on an accepted upgrade, the
// remainder is queued in c.flushing so it is sent before any WebSocket frames.
// Called exclusively on the owning listener goroutine.
func (c *Conn) writeHandshake(resp []byte, keepRemainder bool) error {
	for len(resp) > 0 {
		n, err := unix.Write(int(c.fd), resp)
		if n > 0 {
			resp = resp[n:]
		}
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) {
				if !keepRemainder {
					return nil
				}
				if c.flushing == nil {
					c.flushing = c.acquireOutBuf()
				}
				c.flushing.appendRaw(resp)
				return nil
			}
			return err
		}
	}

	return nil
}

func (c *Conn) acquireReadBuffer() *rbuf {
	if c.readbuf == nil {
		c.readbuf = c.listener.readbufpool.Get().(*rbuf)
		c.state.Or(stateHasReadBuf)
	}

	return c.readbuf
}

func (c *Conn) releaseReadBuffer() {
	if c.readbuf == nil {
		return
	}

	c.readbuf.h.reset()
	c.readbuf.b.reset()
	c.readbuf.resetControl()
	c.readbuf.resetMessage()
	c.listener.readbufpool.Put(c.readbuf)
	c.readbuf = nil
	c.state.And(^stateHasReadBuf)
}

func (c *Conn) tryReleaseReadBuffer() {
	if c.readbuf == nil || c.readbuf.h.remaining > 0 || c.readbuf.b.buffered() > 0 || c.readbuf.flen > 0 || len(c.readbuf.m) > 0 {
		return
	}

	c.releaseReadBuffer()
}

func (c *Conn) hasReadBuf() bool {
	return c.state.Load()&stateHasReadBuf != 0
}

func (c *Conn) acquireOutBuf() *outbuf {
	if c.listener != nil && c.listener.writebufpool != nil {
		return c.listener.writebufpool.Get().(*outbuf)
	}
	return &outbuf{b: make([]byte, 0, DefaultBufferSize)}
}

func (c *Conn) releaseOutBuf(o *outbuf) {
	if o == nil {
		return
	}
	o.reset()
	if c.listener != nil && c.listener.writebufpool != nil {
		c.listener.writebufpool.Put(o)
	}
}

func (c *Conn) discardOutLocked() {
	if c.out != nil {
		c.releaseOutBuf(c.out)
		c.out = nil
	}
	if c.state.Load()&stateOutFull != 0 {
		c.state.And(^stateOutFull)
	}
}

func (c *Conn) markClosedOnLoop() {
	c.loopFlags |= loopClosed

	c.outMu.Lock()
	c.outFlags = (c.outFlags | outClosing | outClosed) &^ (outQueued | outDeferred)
	c.state.Or(stateClosing | stateClosed | stateDisconnecting)
	c.discardOutLocked()
	c.outMu.Unlock()

	if c.flushing != nil {
		c.releaseOutBuf(c.flushing)
		c.flushing = nil
	}
}

func (c *Conn) closing() bool {
	return c.state.Load()&stateClosing != 0
}

func (c *Conn) closed() bool {
	return c.state.Load()&stateClosed != 0
}

func (c *Conn) disconnecting() bool {
	return c.state.Load()&stateDisconnecting != 0
}
