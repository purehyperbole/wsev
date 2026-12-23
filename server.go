package wsev

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

var (
	wsAcceptID = []byte("258EAFA5-E914-47DA-95CA-C5AB0DC85B11")
	enc        = base64.StdEncoding
)

const (
	DefaultBufferSize          = 1 << 14
	DefaultBufferFlushDeadline = time.Millisecond * 50
	DefaultReadDeadline        = time.Second
	DefaultWriteDeadline       = time.Second * 10
	DefaultMaxMessageSize      = 1 << 24
	DefaultEpollWaitDeadline   = time.Millisecond * 10
	DefaultEpollEventSize      = 128
)

type option func(s *Server)

// WithReadDeadline sets the read deadline option when reading from sockets that have data available
func WithReadDeadline(deadline time.Duration) option {
	return func(s *Server) {
		s.readDeadline = deadline
	}
}

// WithWriteBufferDeadline sets the timeout for flushing the buffer
// to the underlying connection
func WithWriteBufferDeadline(deadline time.Duration) option {
	return func(s *Server) {
		s.writeBufferDeadline = deadline
	}
}

func WithWriteDeadline(deadline time.Duration) option {
	return func(s *Server) {
		s.writeDeadline = deadline
	}
}

func WithMaxMessageSize(size int64) option {
	return func(s *Server) {
		s.maxMessageSize = size
	}
}

// WithWriteBufferSize sets the size of write buffer used for a connection
// when the buffer exceeds this size, it will be flushed
func WithWriteBufferSize(size int) option {
	return func(s *Server) {
		s.writeBufferSize = size
	}
}

// WithReadBufferSize sets the size of read buffer used for a connection
func WithReadBufferSize(size int) option {
	return func(s *Server) {
		s.readBufferSize = size
	}
}

// WithListeners sets the number of listeners, defaults to GOMAXPROCS
func WithListeners(count int) option {
	return func(s *Server) {
		if count < 0 {
			count = 0
		}
		s.listeners = make([]*listener, count)
	}
}

// WithCheckOrigin configures a custom Origin validation function for WebSocket upgrade requests.
// If nil, the default same-origin check is applied when an Origin header is present.
func WithCheckOrigin(fn func(r *http.Request) bool) option {
	return func(s *Server) {
		s.checkOrigin = fn
	}
}

// WithEpollWaitDuration sets the time an epoll event iteration will wait until returning with the currently available events
func WithEpollWaitDuration(duration time.Duration) option {
	return func(s *Server) {
		s.epollWaitDuration = duration
	}
}

// WithEpollEventSize sets the size of the buffer that holds epoll events
func WithEpollEventSize(size int) option {
	return func(s *Server) {
		s.epollEventSize = size
	}
}

type Handler struct {
	// OnConnect is invoked upon a new connection
	OnConnect func(conn *Conn)
	// OnDisconnect is invoked when an existing connection disconnects
	OnDisconnect func(conn *Conn, err error)
	// OnPing is invoked when a connection sends a websocket ping frame
	OnPing func(conn *Conn)
	// OnPong is invoked when a connection sends a websocket pong frame
	OnPong func(conn *Conn)
	// OnMessage is invoked when a connection sends either a text or
	// binary message. the msg buffer that is passed is only safe for
	// use until the callback returns
	OnMessage func(conn *Conn, msg []byte)
	// OnBinary is invoked when a connection sends a binary message.
	// the msg buffer that is passed is only safe for use until the
	// callback returns
	OnBinary func(conn *Conn, msg []byte)
	// OnText is invoked when a connection sends a text message.
	// the msg buffer that is passed is only safe for use until the
	// callback returns
	OnText func(conn *Conn, msg string)
	// OnError is invoked when an error occurs
	OnError func(err error, isFatal bool)
}

type Server struct {
	rbuffers            sync.Pool
	wbuffers            sync.Pool
	handler             *Handler
	checkOrigin         func(*http.Request) bool
	listeners           []*listener
	readDeadline        time.Duration
	writeBufferDeadline time.Duration
	writeDeadline       time.Duration
	maxMessageSize      int64
	epollWaitDuration   time.Duration
	epollEventSize      int
	readBufferSize      int
	writeBufferSize     int
}

func New(handler *Handler, opts ...option) *Server {
	if handler == nil {
		handler = &Handler{}
	}

	s := &Server{
		handler:             handler,
		listeners:           make([]*listener, runtime.GOMAXPROCS(0)),
		readDeadline:        DefaultReadDeadline,
		writeBufferDeadline: DefaultBufferFlushDeadline,
		writeDeadline:       DefaultWriteDeadline,
		maxMessageSize:      DefaultMaxMessageSize,
		epollEventSize:      DefaultEpollEventSize,
		epollWaitDuration:   DefaultEpollWaitDeadline,
		readBufferSize:      DefaultBufferSize,
		writeBufferSize:     DefaultBufferSize,
	}

	for i := range opts {
		opts[i](s)
	}

	maxPooledCap := s.readBufferSize * 4
	if maxPooledCap < 64*1024 {
		maxPooledCap = 64 * 1024
	}

	s.rbuffers = sync.Pool{
		New: func() any {
			cbuf, err := newCircbuf(s.readBufferSize)
			if err != nil {
				panic(err)
			}

			return &rbuf{
				b:       cbuf,
				f:       bytes.NewBuffer(make([]byte, 0, 64)),
				m:       bytes.NewBuffer(make([]byte, 0, s.readBufferSize)),
				initCap: s.readBufferSize,
				maxCap:  maxPooledCap,
			}
		},
	}

	s.wbuffers = sync.Pool{
		New: func() any {
			return &wbuf{
				b: bufio.NewWriterSize(nil, s.writeBufferSize),
				c: newWriteCodec(),
			}
		},
	}

	return s
}

func (s *Server) Serve(port int) error {
	if len(s.listeners) < 1 {
		return errors.New("listener count must be positive")
	}

	if s.epollEventSize < 1 {
		return errors.New("epoll event size must be positive")
	}

	if s.readBufferSize <= 0 || s.readBufferSize%os.Getpagesize() != 0 {
		return errors.New("read buffer size must be a positive multiple of the OS page size")
	}

	cleanup := func(listeners []*listener) {
		for i := 0; i < len(listeners); i++ {
			if listeners[i] != nil {
				_ = listeners[i].shutdown()
				listeners[i] = nil
			}
		}
	}

	lc := net.ListenConfig{
		Control: func(network, address string, c syscall.RawConn) error {
			var serr error

			err := c.Control(func(fd uintptr) {
				// set SO_REUSEPORT so multiple listeners can listen on the same port
				serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
			})

			if err != nil {
				return err
			}

			return serr
		},
	}

	for i := 0; i < len(s.listeners); i++ {
		socket, err := lc.Listen(context.Background(), "tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			cleanup(s.listeners[:i])
			return err
		}

		fd, err := unix.EpollCreate1(unix.EPOLL_CLOEXEC)
		if err != nil {
			_ = socket.Close()
			cleanup(s.listeners[:i])
			return err
		}

		wakefd, err := unix.Eventfd(0, unix.EFD_NONBLOCK|unix.EFD_CLOEXEC)
		if err != nil {
			_ = unix.Close(fd)
			_ = socket.Close()
			cleanup(s.listeners[:i])
			return err
		}

		err = unix.EpollCtl(fd, syscall.EPOLL_CTL_ADD, wakefd, &unix.EpollEvent{Events: unix.EPOLLIN, Fd: int32(wakefd)})
		if err != nil {
			_ = unix.Close(wakefd)
			_ = unix.Close(fd)
			_ = socket.Close()
			cleanup(s.listeners[:i])
			return err
		}

		l := newListener(
			fd,
			wakefd,
			socket,
			s.handler,
			s.checkOrigin,
			s.epollEventSize,
			s.epollWaitDuration,
			&s.rbuffers,
			&s.wbuffers,
			s.readDeadline,
			s.writeBufferDeadline,
			s.writeDeadline,
			s.writeBufferSize,
			s.maxMessageSize,
		)

		s.listeners[i] = l

		l.wg.Add(1)
		go func(l *listener) {
			defer l.wg.Done()
			s.accept(l)
		}(l)
	}

	return nil
}

func (s *Server) accept(l *listener) {
	var backoff time.Duration

	for {
		conn, err := l.socket.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}

			s.error(err, false)

			backoff = min(max(backoff*2, 5*time.Millisecond), time.Second)
			time.Sleep(backoff)

			continue
		}

		backoff = 0

		fd, raw := connectionRaw(conn)
		l.register(fd, raw, conn)
	}
}

// Close closes all of the http servers
func (s *Server) Close() error {
	var errs []error

	for i := range s.listeners {
		if s.listeners[i] == nil {
			continue
		}
		if err := s.listeners[i].shutdown(); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func (s *Server) error(err error, isFatal bool) {
	if s.handler.OnError != nil {
		s.handler.OnError(err, isFatal)
	}
}

func handshakeEnd(cb *circbuf) int {
	b, err := cb.peek(cb.buffered())
	if err != nil {
		return -1
	}

	i := bytes.Index(b, []byte("\r\n\r\n"))
	if i < 0 {
		return -1
	}

	return i + 4
}

func acceptWs(conn *Conn, buf *rbuf, end int, rb *bufio.Reader, checkOrigin func(*http.Request) bool) error {
	request, err := buf.b.peek(end)
	if err != nil {
		return err
	}

	// wrap our read buffer in a temporary bufio reader
	rb.Reset(bytes.NewReader(request))

	// https://datatracker.ietf.org/doc/html/rfc6455#section-4.2.1
	r, err := http.ReadRequest(rb)
	if err != nil {
		return err
	}

	err = buf.b.advanceRead(end)
	if err != nil {
		return err
	}

	conn.armWriteDeadline()

	h := r.Header

	conn.xforwardedfor = h.Get("X-Forwarded-For")

	// check the client is running at least HTTP/1.1
	if !r.ProtoAtLeast(1, 1) {
		return writeHeader(
			conn.Conn,
			http.StatusUpgradeRequired,
			errors.New("unsupported client http version"),
		)
	}

	// check this is a get request
	if r.Method != http.MethodGet {
		return writeHeader(
			conn.Conn,
			http.StatusUpgradeRequired,
			errors.New("unsupported http method"),
		)
	}

	// check request header contains the 'Connection: Upgrade' and 'Upgrade: websocket' headers
	if !headerHasToken(h, "Connection", "upgrade") || !headerHasToken(h, "Upgrade", "websocket") {
		return writeHeader(
			conn.Conn,
			http.StatusUpgradeRequired,
			errors.New("invalid upgrade headers"),
		)
	}

	// validate Sec-WebSocket-Key header
	socketKey, err := enc.DecodeString(h.Get("Sec-WebSocket-Key"))
	if err != nil {
		return writeHeader(
			conn.Conn,
			http.StatusUpgradeRequired,
			errors.New("invalid Sec-Websocket-Key base64"),
		)
	}

	// check Sec-WebSocket-Key is at least 16 bytes
	if len(socketKey) != 16 {
		return writeHeader(
			conn.Conn,
			http.StatusUpgradeRequired,
			errors.New("invalid Sec-Websocket-Key base64 length"),
		)
	}

	// check the client is running websocket version 13
	if h.Get("Sec-WebSocket-Version") != "13" {
		_, _ = fmt.Fprintf(
			conn.Conn,
			"HTTP/1.1 %d %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
			http.StatusUpgradeRequired,
			http.StatusText(http.StatusUpgradeRequired),
		)
		return errors.New("invalid Sec-Websocket-Version")
	}

	if checkOrigin != nil {
		if !checkOrigin(r) {
			return writeHeader(
				conn.Conn,
				http.StatusForbidden,
				errors.New("origin rejected"),
			)
		}
	} else {
		origin := h.Get("Origin")
		if origin != "" {
			o, err := url.Parse(origin)
			if err != nil {
				return writeHeader(
					conn.Conn,
					http.StatusForbidden,
					errors.New("invalid Origin header"),
				)
			}

			if !strings.EqualFold(o.Host, r.Host) {
				return writeHeader(
					conn.Conn,
					http.StatusForbidden,
					errors.New("origin header does not match hostname"),
				)
			}
		}
	}

	// https://datatracker.ietf.org/doc/html/rfc6455#section-4.2.2

	// hash the key with the unique string specified by the spec
	sh := sha1.New()
	sh.Write([]byte(h.Get("Sec-WebSocket-Key")))
	sh.Write(wsAcceptID)

	// write response
	_, err = fmt.Fprintf(
		conn.Conn,
		"HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n",
		enc.EncodeToString(sh.Sum(nil)),
	)

	if err != nil {
		return err
	}

	return nil
}

func headerHasToken(h http.Header, name, token string) bool {
	for _, value := range h.Values(name) {
		for _, t := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}

	return false
}

func connectionRaw(conn net.Conn) (int, syscall.RawConn) {
	sc, ok := conn.(syscall.Conn)
	if !ok {
		return -1, nil
	}

	raw, err := sc.SyscallConn()
	if err != nil {
		return -1, nil
	}

	var fd int
	err = raw.Control(func(f uintptr) {
		fd = int(f)
	})

	if err != nil {
		return -1, nil
	}

	return fd, raw
}

func writeHeader(conn net.Conn, status int, err error) error {
	_, _ = fmt.Fprintf(
		conn,
		"HTTP/1.1 %d %s\r\n\r\n",
		status,
		http.StatusText(status),
	)
	return err
}
