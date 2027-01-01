package wsev

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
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
		// immediate: true,
	}
	ErrUnmaskedFrame error = &closeError{
		Status: CloseStatusProtocolError,
		Reason: "client frames must be masked",
	}
	ErrInvalidOpCode error = &closeError{
		Status: CloseStatusProtocolError,
		Reason: "invalid or reserved op code",
		// immediate: true,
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

type disconnection struct {
	conn *Conn
	err  error
}

type listener struct {
	id            int
	handler       *Handler
	codec         *codec
	readbuf       *bufio.Reader
	readbufpool   *sync.Pool
	writebufpool  *sync.Pool
	checkOrigin   func(*http.Request) bool
	timerheap     heap
	timermu       sync.Mutex
	retiredMu     sync.Mutex
	retired       []*Conn
	disconnects   []disconnection
	conns         *smap[int, *Conn]
	socket        net.Listener
	readDeadline  time.Duration
	flushDeadline time.Duration
	writeDeadline time.Duration
	maxMessage    int64
	writebufsize  int
	startedAt     time.Time
	purgeInterval int64
	activityStep  int64
	lastPurge     int64
	closed        atomic.Bool
	wg            sync.WaitGroup
	fd            atomic.Int32
	wakefd        atomic.Int32
}

func newListener(epollFd, wakeFd int, socket net.Listener, handler *Handler, checkOrigin func(*http.Request) bool, eventCount int, pollWait time.Duration, readbufpool, writebufpool *sync.Pool, readDeadline, flushDeadline, writeDeadline time.Duration, writebufsize int, maxMessage int64) *listener {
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

	l := &listener{
		socket:        socket,
		checkOrigin:   checkOrigin,
		maxMessage:    maxMessage,
		readDeadline:  readDeadline,
		flushDeadline: flushDeadline,
		writeDeadline: writeDeadline,
		writebufsize:  writebufsize,
		startedAt:     time.Now(),
		purgeInterval: purgeInterval.Nanoseconds(),
		activityStep:  activityStep.Nanoseconds(),
		readbufpool:   readbufpool,
		writebufpool:  writebufpool,
		readbuf:       bufio.NewReaderSize(nil, DefaultBufferSize),
		codec:         newCodec(),
		handler:       handler,
		conns:         newSmap[int, *Conn](),
	}
	l.fd.Store(int32(epollFd))
	l.wakefd.Store(int32(wakeFd))

	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		l.handleEvents(eventCount, pollWait)
	}()

	return l
}

func (l *listener) handleEvents(eventCount int, pollWait time.Duration) {
	defer l.drainRetired()

	epfd := int(l.fd.Load())
	wakefd := int(l.wakefd.Load())
	events := make([]syscall.EpollEvent, eventCount)

	// wait for epoll to return some events
	for {
		if l.closed.Load() {
			return
		}

		ec, err := syscall.EpollWait(epfd, events, int(pollWait.Milliseconds()))
		if err != nil {
			// ignore interupted syscall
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

		l.drainRetired()
		l.purgeIdle()

		if ec < 1 {
			continue
		}

		now := l.monoNow()

		for i := 0; i < ec; i++ {
			fd := int(events[i].Fd)
			if fd == wakefd {
				if l.closed.Load() {
					return
				}
				var b [8]byte
				_, _ = unix.Read(wakefd, b[:])
				continue
			}

			cn, ok := l.conns.load(fd)
			if !ok {
				continue
			}

			hup := events[i].Events&unix.POLLHUP != 0
			hasIn := events[i].Events&unix.POLLIN != 0

			if hup && !hasIn {
				l.disconnect(fd, cn, io.EOF)
				continue
			}

			buf := cn.acquireReadBuffer()

			// buffer data from the underlying connection
			err = cn.buffer()
			if err != nil {
				if errors.Is(err, syscall.EAGAIN) {
					if hup {
						l.disconnect(fd, cn, io.EOF)
					}
				} else {
					// there's no data left to read
					l.disconnect(fd, cn, err)
				}
				continue
			}

			const maxReads = 10
			reads := 1

			// read until there is no more data in the read buffer.
			// limit additional socket reads per epoll wakeup so we don't get
			// dominated by a single connection
			for !cn.closed() {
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

				// upgrade the connection and write upgrade negotiation
				// response directly to underlying connection
				if !cn.upgraded() {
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

					cn.upgrade()

					err = acceptWs(cn, buf, end, l.readbuf, l.checkOrigin)
					if err != nil {
						l.disconnect(fd, cn, err)
						break
					}

					if l.handler.OnConnect != nil {
						l.handler.OnConnect(cn)
					}

					continue
				}

				err = l.read(events[i].Fd, cn, buf)
				if err != nil {
					if errors.Is(err, ErrDataNeeded) {
						if reads >= maxReads {
							break
						}

						err = cn.buffer()
						if err != nil {
							if !errors.Is(err, syscall.EAGAIN) {
								// there's no data left to read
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
			}

			if cn.closed() {
				cn.releaseReadBuffer()
			} else {
				cn.tryReleaseReadBuffer()
			}

			if cn.heapindex.Load() > HeapRemoved && now-cn.lastActivity >= l.activityStep {
				cn.lastActivity = now
				// reset the timer on the connection
				l.timermu.Lock()
				l.timerheap.increase(cn, now)
				l.timermu.Unlock()
			}
		}
	}
}

func (l *listener) read(fd int32, conn *Conn, buf *rbuf) error {
	if conn.closed() {
		return ErrConnectionAlreadyClosed
	}

	op, payload, inlineConsume, err := l.assembleFrame(conn, buf)
	if err != nil {
		ce, ok := err.(*closeError)
		if !ok {
			return err
		}

		if conn.closing() {
			// we've already sent a closing handshake and received an invalid frame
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
		// if we have a non-close frame after we have started the closing handshake, skip it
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
			conn.close()
			_ = conn.shutdownSocket()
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

	// validate this frame after we have read data to avoid
	// epoll waking us up again to read the remaining bytes
	if buf.h.Rsv > 0 {
		// we don't support rsv bits > 0
		return 0, nil, 0, ErrInvalidRSVBits
	}

	if !buf.h.Masked {
		return 0, nil, 0, ErrUnmaskedFrame
	}

	if buf.h.isReserved() {
		// reserved op code used
		return 0, nil, 0, ErrInvalidOpCode
	}

	if buf.h.isControl() {
		if !buf.h.Fin {
			// control frames cannot be fragmented
			return 0, nil, 0, ErrInvalidContinuation
		}
		if buf.h.Length > 125 {
			// control frames cannot have payloads over 125 bytes
			return 0, nil, 0, ErrInvalidControlLength
		}
		if buf.h.OpCode == opClose && buf.h.Length == 1 {
			return 0, nil, 0, ErrInvalidCloseReason
		}
	}

	var isMessage bool

	switch buf.h.OpCode {
	case opText, opBinary:
		// try to set a continuation op code
		if !conn.setContinuation(buf.h.OpCode) {
			// if this is a text or binary message and not final
			// and we coudln't set the op code for a continuation
			// due to an existing cotinuation, fail
			return 0, nil, 0, ErrInvalidContinuation
		}

		if !buf.h.Fin {
			// return this frame as a continuation
			buf.h.OpCode = opContinuation
		} else {
			// reset the continuation as this is a final frame
			conn.resetContinuation()
		}

		isMessage = true
	case opContinuation:
		if conn.continuation() == 0 {
			// we've received a continuation frame
			// that was not started with a text or
			// binary op frame, so fail
			return 0, nil, 0, ErrInvalidContinuation
		}

		isMessage = true

		if buf.h.Fin {
			// we've reached the last continuation frame
			// so reset the op code and give this header
			// its real opcode
			buf.h.OpCode = conn.continuation()
			conn.resetContinuation()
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
		// we haven't finished this frame yet, so wait
		// for more data be buffered if available
		return 0, nil, 0, ErrDataNeeded
	}

	op := buf.h.OpCode
	buf.h.reset()

	if isMessage {
		return op, buf.m, 0, nil
	}

	payload := buf.f[:buf.flen]

	// validate control payload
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

func (l *listener) register(fd int, raw syscall.RawConn, conn net.Conn) {
	if fd < 0 || l.closed.Load() {
		_ = conn.Close()
		return
	}

	err := unix.SetNonblock(fd, true)
	if err != nil {
		_ = conn.Close()
		l.error(fmt.Errorf("failed to set non-blocking socket: %w", err), false)
		return
	}

	bc := newBufConn(
		conn,
		fd,
		raw,
		l.readbufpool,
		l.writebufpool,
		l.flushDeadline,
		l.writeDeadline,
		func(bc *Conn, err error) {
			l.closeRemote(fd, bc, err)
		},
	)

	bc.listenerID = l.id

	now := l.monoNow()
	bc.lastActivity = now

	l.timermu.Lock()
	l.timerheap.push(now, bc)
	l.timermu.Unlock()

	l.conns.store(fd, bc)

	epfd := int(l.fd.Load())
	if epfd < 0 {
		smapCompareAndDelete(l.conns, fd, bc)
		l.timermu.Lock()
		l.timerheap.delete(bc)
		l.timermu.Unlock()
		_ = conn.Close()
		return
	}

	err = unix.EpollCtl(epfd, syscall.EPOLL_CTL_ADD, fd, &unix.EpollEvent{Events: unix.POLLIN | unix.POLLHUP, Fd: int32(fd)})
	if err != nil {
		smapCompareAndDelete(l.conns, fd, bc)
		l.timermu.Lock()
		l.timerheap.delete(bc)
		l.timermu.Unlock()
		_ = conn.Close()
		if !l.closed.Load() {
			l.error(fmt.Errorf("failed to add conn fd to epoll: %w", err), false)
		}
		return
	}
}

func (l *listener) monoNow() int64 {
	return time.Since(l.startedAt).Nanoseconds()
}

func (l *listener) purgeIdle() {
	now := l.monoNow()

	if now-l.lastPurge < l.purgeInterval {
		return
	}

	l.lastPurge = now

	cutoff := now - l.readDeadline.Nanoseconds()

	var expired []*Conn

	l.timermu.Lock()
	for {
		conn := l.timerheap.popIf(cutoff)
		if conn == nil {
			break
		}

		expired = append(expired, conn)
	}
	l.timermu.Unlock()

	for _, conn := range expired {
		err := conn.closeImmediatelyWith(CloseStatusGoingAway, ErrConnectionTimeout.Reason, true, ErrConnectionTimeout)
		if err == ErrConnectionAlreadyClosed {
			conn.close()
			conn.quit(conn, ErrConnectionTimeout)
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

func (l *listener) drainRetired() {
	l.retiredMu.Lock()
	if len(l.retired) == 0 && len(l.disconnects) == 0 {
		l.retiredMu.Unlock()
		return
	}
	conns := l.retired
	disconnects := l.disconnects
	l.retired = nil
	l.disconnects = nil
	l.retiredMu.Unlock()

	for _, c := range conns {
		c.releaseReadBuffer()
	}

	if l.handler.OnDisconnect != nil {
		for _, d := range disconnects {
			l.handler.OnDisconnect(d.conn, d.err)
		}
	}
}

func (l *listener) disconnect(fd int, conn *Conn, derr error) {
	if l.teardown(fd, conn, derr) && l.handler.OnDisconnect != nil {
		l.handler.OnDisconnect(conn, derr)
	}
	conn.releaseReadBuffer()
}

func (l *listener) closeRemote(fd int, conn *Conn, derr error) {
	if !l.teardown(fd, conn, derr) || l.handler.OnDisconnect == nil {
		return
	}

	l.retiredMu.Lock()
	l.disconnects = append(l.disconnects, disconnection{conn: conn, err: derr})
	l.retiredMu.Unlock()

	if wakefd := int(l.wakefd.Load()); wakefd >= 0 {
		var one [8]byte
		one[0] = 1
		_, _ = unix.Write(wakefd, one[:])
	}
}

func (l *listener) teardown(fd int, conn *Conn, derr error) bool {
	if l.conns == nil || !smapCompareAndDelete(l.conns, fd, conn) {
		return false
	}

	if epfd := int(l.fd.Load()); epfd >= 0 {
		err := unix.EpollCtl(epfd, syscall.EPOLL_CTL_DEL, fd, &unix.EpollEvent{Events: unix.POLLIN | unix.POLLHUP, Fd: int32(fd)})
		if err != nil {
			if !errors.Is(err, syscall.EBADF) && !errors.Is(err, syscall.ENOENT) {
				l.error(err, false)
			}
		}
	}

	err := conn.Conn.Close()
	if err != nil {
		if !errors.Is(err, net.ErrClosed) {
			l.error(err, false)
		}
	}

	if conn.heapindex.Load() > HeapRemoved {
		l.timermu.Lock()
		l.timerheap.delete(conn)
		l.timermu.Unlock()
	}

	if conn.hasreadbuf.Load() {
		l.retiredMu.Lock()
		l.retired = append(l.retired, conn)
		l.retiredMu.Unlock()
	}

	return true
}

func (l *listener) shutdown() error {
	l.closed.Store(true)

	var errs []error

	if l.socket != nil {
		if err := l.socket.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}

	if wakefd := int(l.wakefd.Load()); wakefd >= 0 {
		var one [8]byte
		one[0] = 1
		_, _ = unix.Write(wakefd, one[:])
	}

	if l.conns != nil {
		l.conns.rangeEntries(func(fd int, conn *Conn) bool {
			l.closeRemote(fd, conn, net.ErrClosed)
			return true
		})
	}

	l.wg.Wait()

	if l.conns != nil {
		l.conns.rangeEntries(func(fd int, conn *Conn) bool {
			l.closeRemote(fd, conn, net.ErrClosed)
			return true
		})
	}
	l.drainRetired()

	if wakefd := int(l.wakefd.Swap(-1)); wakefd >= 0 {
		if err := unix.Close(wakefd); err != nil && !errors.Is(err, syscall.EBADF) {
			errs = append(errs, err)
		}
	}

	if epfd := int(l.fd.Swap(-1)); epfd >= 0 {
		if err := unix.Close(epfd); err != nil && !errors.Is(err, syscall.EBADF) {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}
