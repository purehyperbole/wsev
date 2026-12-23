package wsev

import (
	"bufio"
	"bytes"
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
	"unicode/utf8"

	"github.com/purehyperbole/wsev/internal/smap"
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

type listener struct {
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
	conns         *smap.Map[int, *Conn]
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
		conns:         smap.New[int, *Conn](),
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

			cn, ok := l.conns.Load(fd)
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

	op, err := l.assembleFrame(conn, buf)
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
		switch op {
		case opText, opBinary:
			buf.resetMessage()
		case opPing, opPong:
			buf.f.Reset()
		}
		return nil
	}

	switch op {
	case opText:
		if !utf8.Valid(buf.m.Bytes()) {
			buf.resetMessage()
			return conn.CloseWith(CloseStatusInvalidFramePayloadData, "invalid utf8 payload", false)
		}

		if l.handler.OnMessage != nil {
			l.handler.OnMessage(conn, buf.m.Bytes())
		} else if l.handler.OnText != nil {
			l.handler.OnText(conn, buf.m.String())
		}

		buf.resetMessage()
	case opBinary:
		if l.handler.OnMessage != nil {
			l.handler.OnMessage(conn, buf.m.Bytes())
		} else if l.handler.OnBinary != nil {
			l.handler.OnBinary(conn, buf.m.Bytes())
		}

		buf.resetMessage()
	case opClose:
		buf.f.Reset()
		if conn.closing() {
			conn.close()
			_ = conn.shutdownSocket()
			l.disconnect(int(fd), conn, nil)
			return nil
		}

		return conn.CloseWith(CloseStatusNormalClosure, "normal closure", true)
	case opPing:
		if conn.closing() {
			return nil
		}

		err = l.pongWs(conn, buf)
		if err != nil {
			return err
		}

		if l.handler.OnPing != nil {
			l.handler.OnPing(conn)
		}

		buf.f.Reset()
	case opPong:
		if l.handler.OnPong != nil {
			l.handler.OnPong(conn)
		}

		buf.f.Reset()
	case opContinuation:
		return nil
	}

	return nil
}

// reads a frame and outputs its payload into a frame, text or binary buffer
func (l *listener) assembleFrame(conn *Conn, buf *rbuf) (opCode, error) {
	err := l.codec.ReadHeader(&buf.h, buf.b)
	if err != nil {
		return 0, err
	}

	// validate this frame after we have read data to avoid
	// epoll waking us up again to read the remaining bytes
	if buf.h.Rsv > 0 {
		// we don't support rsv bits > 0
		return 0, ErrInvalidRSVBits
	}

	if !buf.h.Masked {
		return 0, ErrUnmaskedFrame
	}

	if buf.h.isReserved() {
		// reserved op code used
		return 0, ErrInvalidOpCode
	}

	if buf.h.isControl() {
		if !buf.h.Fin {
			// control frames cannot be fragmented
			return 0, ErrInvalidContinuation
		}
		if buf.h.Length > 125 {
			// control frames cannot have payloads over 125 bytes
			return 0, ErrInvalidControlLength
		}
		if buf.h.OpCode == opClose && buf.h.Length == 1 {
			return 0, ErrInvalidCloseReason
		}
	}

	var buffer *bytes.Buffer

	switch buf.h.OpCode {
	case opText, opBinary:
		// try to set a continuation op code
		if !conn.setContinuation(buf.h.OpCode) {
			// if this is a text or binary message and not final
			// and we coudln't set the op code for a continuation
			// due to an existing cotinuation, fail
			return 0, ErrInvalidContinuation
		}

		if !buf.h.Fin {
			// return this frame as a continuation
			buf.h.OpCode = opContinuation
		} else {
			// reset the continuation as this is a final frame
			conn.resetContinuation()
		}

		buffer = buf.m
	case opContinuation:
		if conn.continuation() == 0 {
			// we've received a continuation frame
			// that was not started with a text or
			// binary op frame, so fail
			return 0, ErrInvalidContinuation
		} else {
			// select the message buffer to write the continuation
			// payload into
			buffer = buf.m

			if buf.h.Fin {
				// we've reached the last continuation frame
				// so reset the op code and give this header
				// its real opcode
				buf.h.OpCode = conn.continuation()
				conn.resetContinuation()
			}
		}
	default:
		// use our frame buffer here
		buffer = buf.f
	}

	if buffer == buf.m && l.maxMessage > 0 && (buf.h.remaining < 0 || buf.h.remaining > l.maxMessage-int64(buf.m.Len())) {
		return 0, ErrMessageTooBig
	}

	// copy our buffered frame data to our message buffer
	if buf.h.remaining <= int64(buf.b.buffered()) {
		n := int(buf.h.remaining)
		peeked, err := buf.b.peek(n)
		if err != nil {
			return 0, err
		}

		_, _ = buffer.Write(peeked)

		buf.b.advanceRead(n)

		buf.h.remaining = 0
	} else {
		n := buf.b.buffered()
		peeked, err := buf.b.peek(n)
		if err != nil {
			return 0, err
		}

		_, _ = buffer.Write(peeked)

		buf.h.remaining -= int64(n)

		err = buf.b.advanceRead(n)
		if err != nil {
			return 0, err
		}
	}

	if buf.h.remaining > 0 {
		// we haven't finished this frame yet, so wait
		// for more data be buffered if available
		return 0, ErrDataNeeded
	}

	defer buf.h.reset()

	if buf.h.Masked {
		// apply mask to frame we've just read
		cipher(
			buffer.Bytes()[buffer.Len()-int(buf.h.Length):],
			buf.h.Mask,
			0,
		)
	}

	// validate the payload
	switch buf.h.OpCode {
	case opClose:
		if buf.f.Len() >= 2 {
			code := CloseStatus(binary.BigEndian.Uint16(buf.f.Bytes()[:2]))

			if !isValidCloseStatus(code) {
				return 0, ErrInvalidCloseReason
			}

			if !utf8.Valid(buf.f.Bytes()[2:]) {
				return 0, ErrInvalidCloseEncoding
			}
		}
	}

	return buf.h.OpCode, nil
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
			l.teardown(fd, bc, err)
		},
	)

	now := l.monoNow()
	bc.lastActivity = now

	l.timermu.Lock()
	l.timerheap.push(now, bc)
	l.timermu.Unlock()

	l.conns.Store(fd, bc)

	epfd := int(l.fd.Load())
	if epfd < 0 {
		smap.CompareAndDelete(l.conns, fd, bc)
		l.timermu.Lock()
		l.timerheap.delete(bc)
		l.timermu.Unlock()
		_ = conn.Close()
		return
	}

	err = unix.EpollCtl(epfd, syscall.EPOLL_CTL_ADD, fd, &unix.EpollEvent{Events: unix.POLLIN | unix.POLLHUP, Fd: int32(fd)})
	if err != nil {
		smap.CompareAndDelete(l.conns, fd, bc)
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

func (l *listener) pongWs(conn *Conn, buf *rbuf) error {
	return conn.writeControl(opPong, buf.f.Bytes())
}

func (l *listener) drainRetired() {
	l.retiredMu.Lock()
	if len(l.retired) == 0 {
		l.retiredMu.Unlock()
		return
	}
	conns := l.retired
	l.retired = nil
	l.retiredMu.Unlock()

	for _, c := range conns {
		c.releaseReadBuffer()
	}
}

func (l *listener) disconnect(fd int, conn *Conn, derr error) {
	l.teardown(fd, conn, derr)
	conn.releaseReadBuffer()
}

func (l *listener) teardown(fd int, conn *Conn, derr error) bool {
	if l.conns == nil || !smap.CompareAndDelete(l.conns, fd, conn) {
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

	if l.handler.OnDisconnect != nil {
		l.handler.OnDisconnect(conn, derr)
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
		l.conns.Range(func(fd int, conn *Conn) bool {
			l.teardown(fd, conn, net.ErrClosed)
			return true
		})
	}

	l.wg.Wait()

	if l.conns != nil {
		l.conns.Range(func(fd int, conn *Conn) bool {
			l.teardown(fd, conn, net.ErrClosed)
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
