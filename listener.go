package wsev

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type closeError struct {
	Reason    string
	Status    CloseStatus
	immediate bool
	shutdown  bool
}

func (e *closeError) Error() string {
	return e.Reason
}

var (
	ErrDataNeeded              = errors.New("not enough data to continue")
	ErrConnectionAlreadyClosed = errors.New("connection already closed")
	ErrConnectionTimeout       = &closeError{
		Status: CloseStatusAbnormalClosure,
		Reason: "connection timeout",
	}
	ErrInvalidRSVBits error = &closeError{
		Status: CloseStatusProtocolError,
		Reason: "non-zero rsv bits not supported",
	}
	ErrUnmaskedFrame error = &closeError{
		Status: CloseStatusProtocolError,
		Reason: "client frames must be masked",
	}
	ErrInvalidOpCode error = &closeError{
		Status: CloseStatusProtocolError,
		Reason: "invalid or reserved op code",
	}
	ErrInvalidContinuation error = &closeError{
		Status: CloseStatusProtocolError,
		Reason: "invalid continuation",
	}
	ErrInvalidPayloadEncoding error = &closeError{
		Status:    CloseStatusInvalidFramePayloadData,
		Reason:    "invalid utf8 payload",
		immediate: true,
	}
	ErrInvalidControlLength error = &closeError{
		Status:    CloseStatusProtocolError,
		Reason:    "control frame payload exceeds 125 bytes",
		immediate: true,
		shutdown:  true,
	}
	ErrInvalidCloseReason error = &closeError{
		Status:    CloseStatusProtocolError,
		Reason:    "close frame reason invalid",
		immediate: true,
		shutdown:  true,
	}
	ErrMessageTooBig error = &closeError{
		Status:    CloseStatusMessageTooBig,
		Reason:    "message too big",
		immediate: true,
		shutdown:  true,
	}
	ErrInvalidCloseEncoding error = &closeError{
		Status:    CloseStatusInvalidFramePayloadData,
		Reason:    "close frame reason invalid",
		immediate: true,
		shutdown:  true,
	}
)

type delayedFlush struct {
	conn    *Conn
	flushAt int64
}

type listener struct {
	id            int
	handler       *Handler
	codec         *codec
	readbuf       *bufio.Reader
	readbufpool   *sync.Pool
	writebufpool  *sync.Pool
	checkOrigin   func(*http.Request) bool
	localAddr     net.Addr
	acceptFn      func() (int, unix.Sockaddr, error)
	readDeadline  time.Duration
	flushDeadline time.Duration
	writeDeadline time.Duration
	maxMessage    int64
	writebufsize  int
	maxPending    int
	startedAt     time.Time
	purgeInterval int64
	activityStep  int64
	lastPurge     int64

	// Single-goroutine owned state (handleEvents only):
	fd           int
	listenFd     int
	wakeFd       int
	conns        map[int]*Conn
	timerheap    heap
	writeBlocked []*Conn
	delayed      []delayedFlush
	delayedHead  int
	pendingDrain []*Conn

	// Cross-goroutine wakeup/write queue (the only shared state):
	inboxMu       sync.Mutex
	pendingWrites []*Conn
	polling       atomic.Bool
	woken         atomic.Bool
	closed        atomic.Bool
	wg            sync.WaitGroup
	shutdownErr   error
}

func newListener(
	id int,
	epollFd, listenFd, wakeFd int,
	localAddr net.Addr,
	handler *Handler,
	checkOrigin func(*http.Request) bool,
	eventCount int,
	pollWait time.Duration,
	readbufpool, writebufpool *sync.Pool,
	readDeadline, flushDeadline, writeDeadline time.Duration,
	writebufsize int,
	maxMessage int64,
) *listener {
	purgeInterval := time.Second
	if readDeadline > 0 && readDeadline/2 < purgeInterval {
		purgeInterval = readDeadline / 2
	}
	if purgeInterval < 10*time.Millisecond {
		purgeInterval = 10 * time.Millisecond
	}

	activityStep := purgeInterval / 2
	if activityStep < 10*time.Millisecond {
		activityStep = 10 * time.Millisecond
	}

	maxPending := writebufsize * 16
	if maxPending < 1<<20 {
		maxPending = 1 << 20
	}

	l := &listener{
		id:            id,
		fd:            epollFd,
		listenFd:      listenFd,
		wakeFd:        wakeFd,
		localAddr:     localAddr,
		checkOrigin:   checkOrigin,
		maxMessage:    maxMessage,
		readDeadline:  readDeadline,
		flushDeadline: flushDeadline,
		writeDeadline: writeDeadline,
		writebufsize:  writebufsize,
		maxPending:    maxPending,
		startedAt:     time.Now(),
		purgeInterval: purgeInterval.Nanoseconds(),
		activityStep:  activityStep.Nanoseconds(),
		readbufpool:   readbufpool,
		writebufpool:  writebufpool,
		readbuf:       bufio.NewReaderSize(nil, DefaultBufferSize),
		codec:         newCodec(),
		handler:       handler,
		conns:         make(map[int]*Conn),
	}

	l.acceptFn = func() (int, unix.Sockaddr, error) {
		return unix.Accept4(l.listenFd, unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC)
	}

	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		l.handleEvents(eventCount, pollWait)
	}()

	return l
}

func (l *listener) notifyWrite(c *Conn) {
	l.inboxMu.Lock()
	if l.closed.Load() {
		l.inboxMu.Unlock()
		return
	}
	l.pendingWrites = append(l.pendingWrites, c)
	if l.polling.Load() && l.woken.CompareAndSwap(false, true) && l.wakeFd >= 0 {
		var one [8]byte
		one[0] = 1
		_, _ = unix.Write(l.wakeFd, one[:])
	}
	l.inboxMu.Unlock()
}

func (l *listener) handleEvents(eventCount int, pollWait time.Duration) {
	defer l.cleanup()

	events := make([]syscall.EpollEvent, eventCount)

	for {
		if l.closed.Load() {
			return
		}

		now := l.monoNow()

		l.flushDelayed(now)
		l.purgeWriteBlocked(now)
		l.purgeIdle(now)

		// Atomically drain any queued writes/closes, or arm polling before EpollWait.
		l.inboxMu.Lock()
		if l.closed.Load() {
			l.inboxMu.Unlock()
			return
		}
		if len(l.pendingWrites) > 0 {
			l.pendingDrain, l.pendingWrites = l.pendingWrites, l.pendingDrain[:0]
			l.inboxMu.Unlock()
			l.processPending(now)
			continue
		}
		l.polling.Store(true)
		l.woken.Store(false)
		l.inboxMu.Unlock()

		timeoutMs := l.pollTimeoutMs(now, pollWait)
		ec, err := syscall.EpollWait(l.fd, events, timeoutMs)
		l.polling.Store(false)

		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}

			if !l.closed.Load() {
				l.error(err, true)
			}
			return
		}

		if l.closed.Load() {
			return
		}

		now = l.monoNow()

		for i := 0; i < ec; i++ {
			fd := int(events[i].Fd)
			if fd == l.wakeFd {
				var b [8]byte
				_, _ = unix.Read(l.wakeFd, b[:])
				continue
			}

			if fd == l.listenFd {
				l.acceptConnections(now)
				continue
			}

			cn, ok := l.conns[fd]
			if !ok {
				continue
			}

			ev := events[i].Events
			hup := ev&unix.EPOLLHUP != 0
			hasErr := ev&unix.EPOLLERR != 0
			hasIn := ev&unix.EPOLLIN != 0
			hasOut := ev&unix.EPOLLOUT != 0

			if hasOut && cn.loopFlags&loopEpollOut != 0 {
				l.flushConn(cn, now, true)
				if cn.loopFlags&loopClosed != 0 {
					continue
				}
			}

			if (hup || hasErr) && !hasIn {
				derr := io.EOF
				if hasErr {
					if serr := socketError(fd); serr != nil {
						derr = serr
					}
				}
				l.disconnect(fd, cn, derr)
				continue
			}

			if !hasIn {
				continue
			}

			l.handleReadable(fd, cn, hup, now)
		}

		// Flush writes and closes produced during this batch on the same tick.
		l.drainPending(now)
	}
}

func (l *listener) pollTimeoutMs(now int64, pollWait time.Duration) int {
	var minRem int64 = -1

	if l.delayedHead < len(l.delayed) {
		rem := l.delayed[l.delayedHead].flushAt - now
		if rem <= 0 {
			return 0
		}
		minRem = rem
	}

	if l.writeDeadline > 0 && len(l.writeBlocked) > 0 {
		wd := l.writeDeadline.Nanoseconds()
		for _, c := range l.writeBlocked {
			rem := (c.writeBlockedAt + wd) - now
			if rem <= 0 {
				return 0
			}
			if minRem < 0 || rem < minRem {
				minRem = rem
			}
		}
	}

	if l.readDeadline > 0 && !l.timerheap.isEmpty() {
		nextExpiry := l.timerheap[0].key + l.readDeadline.Nanoseconds()
		nextPurge := l.lastPurge + l.purgeInterval
		target := nextExpiry
		if nextPurge > target {
			target = nextPurge
		}
		rem := target - now
		if rem <= 0 {
			return 0
		}
		if minRem < 0 || rem < minRem {
			minRem = rem
		}
	}

	if pollWait > 0 {
		pw := pollWait.Nanoseconds()
		if minRem < 0 || pw < minRem {
			minRem = pw
		}
	}

	if minRem < 0 {
		return -1
	}

	// Round up sub-millisecond remainders to 1ms so EpollWait doesn't spin.
	ms := (minRem + int64(time.Millisecond) - 1) / int64(time.Millisecond)
	if ms < 1 {
		return 1
	}
	return int(ms)
}

func (l *listener) drainPending(now int64) {
	l.inboxMu.Lock()
	if len(l.pendingWrites) == 0 {
		l.inboxMu.Unlock()
		return
	}
	l.pendingDrain, l.pendingWrites = l.pendingWrites, l.pendingDrain[:0]
	l.inboxMu.Unlock()

	l.processPending(now)
}

func (l *listener) processPending(now int64) {
	for i, c := range l.pendingDrain {
		l.pendingDrain[i] = nil
		if c != nil && c.loopFlags&loopClosed == 0 {
			l.flushConn(c, now, false)
		}
	}
	l.pendingDrain = l.pendingDrain[:0]
}

func (l *listener) flushDelayed(now int64) {
	for l.delayedHead < len(l.delayed) {
		item := l.delayed[l.delayedHead]
		if item.flushAt > now {
			break
		}
		l.delayed[l.delayedHead] = delayedFlush{}
		l.delayedHead++

		c := item.conn
		if c != nil && c.loopFlags&(loopClosed|loopInDelayed) == loopInDelayed && c.flushAt == item.flushAt {
			c.loopFlags &^= loopInDelayed
			l.flushConn(c, now, true)
		}
	}

	if l.delayedHead == len(l.delayed) {
		l.delayed = l.delayed[:0]
		l.delayedHead = 0
	} else if l.delayedHead > 64 && l.delayedHead*2 >= len(l.delayed) {
		n := copy(l.delayed, l.delayed[l.delayedHead:])
		clear(l.delayed[n:])
		l.delayed = l.delayed[:n]
		l.delayedHead = 0
	}
}

func (l *listener) flushConn(c *Conn, now int64, force bool) {
	if c.loopFlags&loopClosed != 0 {
		return
	}

	useDelay := !force && l.flushDeadline >= time.Millisecond

	c.outMu.Lock()
	if c.outFlags&outHardClose != 0 {
		derr := c.closeErr
		c.discardOutLocked()
		c.outFlags &^= outQueued | outDeferred
		c.outMu.Unlock()
		l.disconnect(int(c.fd), c, derr)
		return
	}

	if c.flushing == nil {
		hasOut := c.out != nil && c.out.len() > 0

		if useDelay && hasOut && c.outFlags&(outFlushImmediate|outDisconnectAfterFlush) == 0 && c.out.len() < l.writebufsize {
			if c.loopFlags&loopInDelayed == 0 {
				c.loopFlags |= loopInDelayed
				c.flushAt = now + l.flushDeadline.Nanoseconds()
				l.delayed = append(l.delayed, delayedFlush{conn: c, flushAt: c.flushAt})
			}
			c.outFlags = (c.outFlags | outDeferred) &^ outQueued
			c.outMu.Unlock()
			return
		}

		c.loopFlags &^= loopInDelayed
		c.outFlags &^= outDeferred | outFlushImmediate

		if hasOut {
			c.flushing = c.out
			c.out = nil
			if c.state.Load()&stateOutFull != 0 {
				c.state.And(^stateOutFull)
			}
		}
		if c.outFlags&outDisconnectAfterFlush != 0 {
			c.loopFlags |= loopDisconnectOnDrain
			c.disconnectOnDrainErr = c.closeErr
			c.outFlags &^= outDisconnectAfterFlush
		}
		if c.flushing == nil {
			c.outFlags &^= outQueued
		}
	}
	c.outMu.Unlock()

	for c.flushing != nil {
		data := c.flushing.bytes()
		if len(data) == 0 {
			c.releaseOutBuf(c.flushing)
			c.flushing = nil
			break
		}

		n, err := unix.Write(int(c.fd), data)
		if n > 0 {
			c.flushing.advance(n)
			if c.loopFlags&loopEpollOut != 0 {
				c.writeBlockedAt = now
			}
		}

		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
				// Leave outQueued set while write-blocked so further writes batch in c.out
				// without waking the event loop until EPOLLOUT fires.
				l.armEpollOut(c, now)
				return
			}
			l.disconnect(int(c.fd), c, err)
			return
		}

		if c.flushing.len() == 0 {
			c.releaseOutBuf(c.flushing)
			c.flushing = nil

			c.outMu.Lock()
			if c.outFlags&outHardClose != 0 {
				derr := c.closeErr
				c.discardOutLocked()
				c.outFlags &^= outQueued | outDeferred
				c.outMu.Unlock()
				l.disconnect(int(c.fd), c, derr)
				return
			}
			if c.out != nil && c.out.len() > 0 {
				c.flushing = c.out
				c.out = nil
				if c.state.Load()&stateOutFull != 0 {
					c.state.And(^stateOutFull)
				}
				c.outFlags &^= outFlushImmediate | outDeferred
				c.loopFlags &^= loopInDelayed
				if c.outFlags&outDisconnectAfterFlush != 0 {
					c.loopFlags |= loopDisconnectOnDrain
					c.disconnectOnDrainErr = c.closeErr
					c.outFlags &^= outDisconnectAfterFlush
				}
				c.outMu.Unlock()
				continue
			}
			if c.outFlags&outDisconnectAfterFlush != 0 {
				c.loopFlags |= loopDisconnectOnDrain
				c.disconnectOnDrainErr = c.closeErr
				c.outFlags &^= outDisconnectAfterFlush
			}
			c.outFlags &^= outQueued | outDeferred
			c.outMu.Unlock()
			break
		}
	}

	if c.loopFlags&loopEpollOut != 0 {
		l.disarmEpollOut(c)
	}

	if c.loopFlags&loopDisconnectOnDrain != 0 {
		_ = unix.Shutdown(int(c.fd), unix.SHUT_RDWR)
		l.disconnect(int(c.fd), c, c.disconnectOnDrainErr)
	}
}

func (l *listener) armEpollOut(c *Conn, now int64) {
	if c.loopFlags&(loopEpollOut|loopClosed) != 0 {
		return
	}

	err := unix.EpollCtl(l.fd, syscall.EPOLL_CTL_MOD, int(c.fd), &unix.EpollEvent{
		Events: unix.EPOLLIN | unix.EPOLLOUT | unix.EPOLLHUP,
		Fd:     c.fd,
	})
	if err != nil {
		if !errors.Is(err, syscall.EBADF) && !errors.Is(err, syscall.ENOENT) {
			l.error(err, false)
		}
		l.disconnect(int(c.fd), c, err)
		return
	}

	c.loopFlags |= loopEpollOut
	c.writeBlockedAt = now
	c.writeBlockedIdx = int32(len(l.writeBlocked))
	l.writeBlocked = append(l.writeBlocked, c)
}

func (l *listener) disarmEpollOut(c *Conn) {
	if c.loopFlags&loopEpollOut == 0 {
		return
	}

	c.loopFlags &^= loopEpollOut
	l.removeWriteBlocked(c)

	if c.loopFlags&loopClosed == 0 && l.fd >= 0 {
		err := unix.EpollCtl(l.fd, syscall.EPOLL_CTL_MOD, int(c.fd), &unix.EpollEvent{
			Events: unix.EPOLLIN | unix.EPOLLHUP,
			Fd:     c.fd,
		})
		if err != nil && !errors.Is(err, syscall.EBADF) && !errors.Is(err, syscall.ENOENT) {
			l.error(err, false)
		}
	}
}

func (l *listener) removeWriteBlocked(c *Conn) {
	idx := int(c.writeBlockedIdx)
	if idx < 0 {
		return
	}
	last := len(l.writeBlocked) - 1
	if idx != last {
		moved := l.writeBlocked[last]
		l.writeBlocked[idx] = moved
		moved.writeBlockedIdx = int32(idx)
	}
	l.writeBlocked[last] = nil
	l.writeBlocked = l.writeBlocked[:last]
	c.writeBlockedIdx = -1
}

func (l *listener) purgeWriteBlocked(now int64) {
	if l.writeDeadline <= 0 || len(l.writeBlocked) == 0 {
		return
	}

	wd := l.writeDeadline.Nanoseconds()
	for i := len(l.writeBlocked) - 1; i >= 0; i-- {
		c := l.writeBlocked[i]
		if now-c.writeBlockedAt >= wd {
			l.disconnect(int(c.fd), c, os.ErrDeadlineExceeded)
		}
	}
}

func (l *listener) handleReadable(fd int, cn *Conn, hup bool, now int64) {
	buf := cn.acquireReadBuffer()

	err := cn.buffer()
	if err != nil {
		if errors.Is(err, syscall.EAGAIN) {
			if hup {
				l.disconnect(fd, cn, io.EOF)
			} else {
				cn.tryReleaseReadBuffer()
			}
		} else {
			l.disconnect(fd, cn, err)
		}
		return
	}

	const maxReads = 10
	reads := 1

	for cn.loopFlags&loopClosed == 0 && !cn.disconnecting() {
		if buf.b.buffered() == 0 {
			if !hup || reads >= maxReads {
				break
			}

			err = cn.buffer()
			if err != nil {
				if errors.Is(err, syscall.EAGAIN) {
					l.disconnect(fd, cn, io.EOF)
				} else {
					l.disconnect(fd, cn, err)
				}
				break
			}

			reads++
			continue
		}

		if cn.loopFlags&loopUpgraded == 0 {
			end := handshakeEnd(buf.b)
			if end < 0 {
				if reads >= maxReads {
					break
				}

				err = cn.buffer()
				if err != nil {
					if !errors.Is(err, syscall.EAGAIN) {
						l.disconnect(fd, cn, err)
					}
					break
				}

				reads++
				continue
			}

			cn.loopFlags |= loopUpgraded

			err = acceptWs(cn, buf, end, l.readbuf, l.checkOrigin)
			if err != nil {
				l.disconnect(fd, cn, err)
				break
			}

			if cn.flushing != nil {
				l.armEpollOut(cn, now)
			}

			if l.handler.OnConnect != nil {
				l.handler.OnConnect(cn)
			}

			continue
		}

		err = l.read(int32(fd), cn, buf)
		if err != nil {
			if errors.Is(err, ErrDataNeeded) {
				if reads >= maxReads {
					break
				}

				err = cn.buffer()
				if err != nil {
					if !errors.Is(err, syscall.EAGAIN) {
						l.disconnect(fd, cn, err)
					}
					break
				}

				reads++
				continue
			}

			l.disconnect(fd, cn, err)
			break
		}

		if cn.state.Load()&stateOutFull != 0 && cn.loopFlags&(loopEpollOut|loopClosed) == 0 {
			l.flushConn(cn, now, false)
		}
	}

	if cn.loopFlags&loopClosed != 0 {
		cn.releaseReadBuffer()
	} else {
		cn.tryReleaseReadBuffer()
	}

	if cn.loopFlags&loopClosed == 0 && cn.heapindex > HeapRemoved && now-cn.lastActivity >= l.activityStep {
		cn.lastActivity = now
		l.timerheap.increase(cn, now)
	}
}

func (l *listener) read(fd int32, conn *Conn, buf *rbuf) error {
	if conn.loopFlags&loopClosed != 0 {
		return ErrConnectionAlreadyClosed
	}

	op, payload, inlineConsume, err := l.assembleFrame(conn, buf)
	if err != nil {
		ce, ok := err.(*closeError)
		if !ok {
			return err
		}

		if conn.closing() {
			return ce
		}

		var cerr error
		if ce.immediate {
			cerr = conn.CloseImmediatelyWith(ce.Status, ce.Reason, ce.shutdown)
		} else {
			cerr = conn.CloseWith(ce.Status, ce.Reason, ce.shutdown)
		}
		if !ce.shutdown {
			buf.h.reset()
			buf.b.reset()
		}

		return cerr
	}

	if conn.closing() && op != opClose {
		if inlineConsume > 0 {
			_ = buf.b.advanceRead(inlineConsume)
		} else {
			switch op {
			case opText, opBinary:
				buf.resetMessage()
			case opPing, opPong:
				buf.resetControl()
			}
		}
		return nil
	}

	switch op {
	case opText:
		if !isValidUTF8(payload) {
			if inlineConsume > 0 {
				_ = buf.b.advanceRead(inlineConsume)
			} else {
				buf.resetMessage()
			}
			return conn.CloseWith(CloseStatusInvalidFramePayloadData, "invalid utf8 payload", false)
		}

		if l.handler.OnMessage != nil {
			l.handler.OnMessage(conn, payload)
		} else if l.handler.OnText != nil {
			l.handler.OnText(conn, string(payload))
		}

		if inlineConsume > 0 {
			_ = buf.b.advanceRead(inlineConsume)
		} else {
			buf.resetMessage()
		}
	case opBinary:
		if l.handler.OnMessage != nil {
			l.handler.OnMessage(conn, payload)
		} else if l.handler.OnBinary != nil {
			l.handler.OnBinary(conn, payload)
		}

		if inlineConsume > 0 {
			_ = buf.b.advanceRead(inlineConsume)
		} else {
			buf.resetMessage()
		}
	case opClose:
		buf.resetControl()
		if conn.closing() {
			_ = unix.Shutdown(int(conn.fd), unix.SHUT_RDWR)
			l.disconnect(int(fd), conn, nil)
			return nil
		}

		return conn.CloseWith(CloseStatusNormalClosure, "normal closure", true)
	case opPing:
		if conn.closing() {
			buf.resetControl()
			return nil
		}

		err = l.pongWs(conn, payload)
		if err != nil {
			return err
		}

		if l.handler.OnPing != nil {
			l.handler.OnPing(conn)
		}

		buf.resetControl()
	case opPong:
		if l.handler.OnPong != nil {
			l.handler.OnPong(conn)
		}

		buf.resetControl()
	case opContinuation:
		return nil
	}

	return nil
}

// assembleFrame decodes and unmasks a frame. For complete unfragmented data frames
// that fit in the circular read buffer, it unmasks in place and returns inlineConsume > 0
// to avoid copying into buf.m; larger or fragmented frames use a fused copy+unmask pass.
func (l *listener) assembleFrame(conn *Conn, buf *rbuf) (opCode, []byte, int, error) {
	err := l.codec.ReadHeader(&buf.h, buf.b)
	if err != nil {
		return 0, nil, 0, err
	}

	if buf.h.Rsv > 0 {
		return 0, nil, 0, ErrInvalidRSVBits
	}

	if !buf.h.Masked {
		return 0, nil, 0, ErrUnmaskedFrame
	}

	if buf.h.isReserved() {
		return 0, nil, 0, ErrInvalidOpCode
	}

	if buf.h.isControl() {
		if !buf.h.Fin {
			return 0, nil, 0, ErrInvalidContinuation
		}
		if buf.h.Length > 125 {
			return 0, nil, 0, ErrInvalidControlLength
		}
		if buf.h.OpCode == opClose && buf.h.Length == 1 {
			return 0, nil, 0, ErrInvalidCloseReason
		}
	}

	var isMessage bool

	switch buf.h.OpCode {
	case opText, opBinary:
		if conn.continuation != 0 {
			return 0, nil, 0, ErrInvalidContinuation
		}
		conn.continuation = buf.h.OpCode

		if !buf.h.Fin {
			buf.h.OpCode = opContinuation
		} else {
			conn.continuation = 0
		}

		isMessage = true
	case opContinuation:
		if conn.continuation == 0 {
			return 0, nil, 0, ErrInvalidContinuation
		}

		isMessage = true

		if buf.h.Fin {
			buf.h.OpCode = conn.continuation
			conn.continuation = 0
		}
	}

	if isMessage && l.maxMessage > 0 && (buf.h.remaining < 0 || buf.h.remaining > l.maxMessage-int64(len(buf.m))) {
		return 0, nil, 0, ErrMessageTooBig
	}

	buffered := buf.b.buffered()

	// Zero-copy fast path: single complete data frame already buffered in circbuf.
	if isMessage && len(buf.m) == 0 && buf.h.Fin && buf.h.remaining == buf.h.Length && buf.h.remaining <= int64(buffered) {
		n := int(buf.h.remaining)
		var payload []byte
		if n > 0 {
			payload, err = buf.b.peek(n)
			if err != nil {
				return 0, nil, 0, err
			}
			if buf.h.Masked {
				maskBytes(payload, buf.h.Mask, 0)
			}
		}

		op := buf.h.OpCode
		buf.h.reset()
		return op, payload, n, nil
	}

	// Fused copy + unmask path for multi-chunk, fragmented, or control frames.
	chunk := buffered
	if buf.h.remaining < int64(chunk) {
		chunk = int(buf.h.remaining)
	}

	if chunk > 0 {
		peeked, err := buf.b.peek(chunk)
		if err != nil {
			return 0, nil, 0, err
		}

		offset := int(buf.h.Length - buf.h.remaining)
		var dst []byte
		if isMessage {
			dst = buf.growMessage(chunk)
		} else {
			dst = buf.f[buf.flen : buf.flen+chunk]
			buf.flen += chunk
		}

		if buf.h.Masked {
			maskBytesCopy(dst, peeked, buf.h.Mask, offset)
		} else {
			copy(dst, peeked)
		}

		buf.h.remaining -= int64(chunk)

		if err = buf.b.advanceRead(chunk); err != nil {
			return 0, nil, 0, err
		}
	}

	if buf.h.remaining > 0 {
		return 0, nil, 0, ErrDataNeeded
	}

	op := buf.h.OpCode
	buf.h.reset()

	if isMessage {
		return op, buf.m, 0, nil
	}

	payload := buf.f[:buf.flen]

	if op == opClose && len(payload) >= 2 {
		code := CloseStatus(binary.BigEndian.Uint16(payload[:2]))

		if !isValidCloseStatus(code) {
			return 0, nil, 0, ErrInvalidCloseReason
		}

		if !isValidUTF8(payload[2:]) {
			return 0, nil, 0, ErrInvalidCloseEncoding
		}
	}

	return op, payload, 0, nil
}

func (l *listener) acceptConnections(now int64) {
	const maxAccepts = 64

	for i := 0; i < maxAccepts; i++ {
		nfd, sa, err := l.acceptFn()
		if err != nil {
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
				return
			}
			if errors.Is(err, unix.EINTR) || errors.Is(err, unix.ECONNABORTED) {
				continue
			}
			if l.closed.Load() && (errors.Is(err, unix.EBADF) || errors.Is(err, unix.EINVAL)) {
				return
			}
			l.error(err, false)
			return
		}

		_ = unix.SetsockoptInt(nfd, unix.IPPROTO_TCP, unix.TCP_NODELAY, 1)

		l.register(nfd, sockaddrToTCPAddr(sa), now)
	}
}

func (l *listener) register(fd int, remoteAddr net.Addr, now int64) {
	if fd < 0 || l.closed.Load() {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
		return
	}

	bc := newConn(fd, l, remoteAddr)
	bc.lastActivity = now

	l.timerheap.push(now, bc)
	l.conns[fd] = bc

	err := unix.EpollCtl(l.fd, syscall.EPOLL_CTL_ADD, fd, &unix.EpollEvent{
		Events: unix.EPOLLIN | unix.EPOLLHUP,
		Fd:     int32(fd),
	})
	if err != nil {
		delete(l.conns, fd)
		l.timerheap.delete(bc)
		_ = unix.Close(fd)
		if !l.closed.Load() {
			l.error(fmt.Errorf("failed to add conn fd to epoll: %w", err), false)
		}
		return
	}
}

func (l *listener) monoNow() int64 {
	return time.Since(l.startedAt).Nanoseconds()
}

func (l *listener) purgeIdle(now int64) {
	if l.readDeadline <= 0 || now-l.lastPurge < l.purgeInterval {
		return
	}

	l.lastPurge = now
	cutoff := now - l.readDeadline.Nanoseconds()

	for {
		conn := l.timerheap.popIf(cutoff)
		if conn == nil {
			break
		}

		err := conn.closeWith(CloseStatusGoingAway, ErrConnectionTimeout.Reason, true, ErrConnectionTimeout)
		if err == ErrConnectionAlreadyClosed {
			l.disconnect(int(conn.fd), conn, ErrConnectionTimeout)
		} else {
			l.flushConn(conn, now, true)
		}
	}
}

func (l *listener) error(err error, isFatal bool) {
	if l.handler.OnError != nil {
		l.handler.OnError(err, isFatal)
	}
}

func (l *listener) pongWs(conn *Conn, payload []byte) error {
	return conn.writeControl(opPong, payload)
}

func (l *listener) disconnect(fd int, conn *Conn, derr error) bool {
	if cur, ok := l.conns[fd]; !ok || cur != conn {
		return false
	}

	delete(l.conns, fd)

	if l.fd >= 0 {
		err := unix.EpollCtl(l.fd, syscall.EPOLL_CTL_DEL, fd, &unix.EpollEvent{
			Events: unix.EPOLLIN | unix.EPOLLHUP,
			Fd:     int32(fd),
		})
		if err != nil && !errors.Is(err, syscall.EBADF) && !errors.Is(err, syscall.ENOENT) {
			l.error(err, false)
		}
	}

	if conn.loopFlags&loopEpollOut != 0 {
		conn.loopFlags &^= loopEpollOut
		l.removeWriteBlocked(conn)
	}

	if conn.heapindex > HeapRemoved {
		l.timerheap.delete(conn)
	}

	conn.loopFlags &^= loopInDelayed
	conn.markClosedOnLoop()
	conn.releaseReadBuffer()

	if fd >= 0 {
		if err := unix.Close(fd); err != nil && !errors.Is(err, syscall.EBADF) {
			l.error(err, false)
		}
	}

	if l.handler.OnDisconnect != nil {
		l.handler.OnDisconnect(conn, derr)
	}

	return true
}

func (l *listener) cleanup() {
	var errs []error

	if l.listenFd >= 0 {
		if l.fd >= 0 {
			_ = unix.EpollCtl(l.fd, syscall.EPOLL_CTL_DEL, l.listenFd, nil)
		}
		if err := unix.Close(l.listenFd); err != nil && !errors.Is(err, syscall.EBADF) {
			errs = append(errs, err)
		}
		l.listenFd = -1
	}

	for fd, conn := range l.conns {
		l.disconnect(fd, conn, net.ErrClosed)
	}

	l.inboxMu.Lock()
	pending := l.pendingWrites
	l.pendingWrites = nil
	l.inboxMu.Unlock()

	for _, c := range pending {
		if c != nil {
			c.outMu.Lock()
			c.discardOutLocked()
			c.outFlags &^= outQueued
			c.outMu.Unlock()
		}
	}

	clear(l.delayed)
	l.delayed = nil
	l.delayedHead = 0

	clear(l.writeBlocked)
	l.writeBlocked = nil

	if l.fd >= 0 {
		if err := unix.Close(l.fd); err != nil && !errors.Is(err, syscall.EBADF) {
			errs = append(errs, err)
		}
		l.fd = -1
	}

	l.shutdownErr = errors.Join(errs...)
}

func (l *listener) shutdown() error {
	l.inboxMu.Lock()
	alreadyClosed := l.closed.Swap(true)
	if !alreadyClosed && l.polling.Load() && l.wakeFd >= 0 {
		var one [8]byte
		one[0] = 1
		_, _ = unix.Write(l.wakeFd, one[:])
	}
	l.inboxMu.Unlock()

	if alreadyClosed {
		return nil
	}

	l.wg.Wait()

	var errs []error
	if l.shutdownErr != nil {
		errs = append(errs, l.shutdownErr)
	}

	l.inboxMu.Lock()
	wakeFd := l.wakeFd
	l.wakeFd = -1
	l.inboxMu.Unlock()

	if wakeFd >= 0 {
		if err := unix.Close(wakeFd); err != nil && !errors.Is(err, syscall.EBADF) {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func socketError(fd int) error {
	n, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
	if err != nil || n == 0 {
		return nil
	}
	return syscall.Errno(n)
}

func sockaddrToTCPAddr(sa unix.Sockaddr) net.Addr {
	switch v := sa.(type) {
	case *unix.SockaddrInet4:
		ip := make(net.IP, net.IPv4len)
		copy(ip, v.Addr[:])
		return &net.TCPAddr{IP: ip, Port: v.Port}
	case *unix.SockaddrInet6:
		ip := make(net.IP, net.IPv6len)
		copy(ip, v.Addr[:])
		return &net.TCPAddr{IP: ip, Port: v.Port}
	default:
		return nil
	}
}
