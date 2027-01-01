package wsev

import (
	"bufio"
	"bytes"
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
	DefaultBufferFlushDeadline = 0
	DefaultReadDeadline        = time.Second
	DefaultWriteDeadline       = time.Second * 10
	DefaultMaxMessageSize      = 1 << 24
	DefaultEpollWaitDeadline   = 0
	DefaultEpollEventSize      = 128
)

type option func(s *Server)

// WithReadDeadline sets the idle read deadline for connections.
func WithReadDeadline(deadline time.Duration) option {
	return func(s *Server) {
		s.readDeadline = deadline
	}
}

// WithWriteBufferDeadline sets an optional delay for batching outbound writes
// across epoll iterations. A zero duration (the default) flushes buffered writes
// immediately at the end of each epoll iteration.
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

// WithWriteBufferSize sets the initial size of the pooled write buffer for a connection.
// When a delayed flush deadline is configured and buffered bytes reach this threshold,
// the buffer is flushed immediately.
func WithWriteBufferSize(size int) option {
	return func(s *Server) {
		s.writeBufferSize = size
	}
}

// WithReadBufferSize sets the size of read buffer used for a connection.
func WithReadBufferSize(size int) option {
	return func(s *Server) {
		s.readBufferSize = size
	}
}

// WithListeners sets the number of listeners, defaults to GOMAXPROCS.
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

// WithEpollWaitDuration sets a maximum cap on how long epoll_wait blocks before returning.
// When zero (the default), epoll_wait sleeps dynamically until the next timer deadline
// or an incoming socket/wakeup event.
func WithEpollWaitDuration(duration time.Duration) option {
	return func(s *Server) {
		s.epollWaitDuration = duration
	}
}

// WithEpollEventSize sets the size of the buffer that holds epoll events.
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

	maxReadPooledCap := s.readBufferSize * 4
	if maxReadPooledCap < 64*1024 {
		maxReadPooledCap = 64 * 1024
	}

	s.rbuffers = sync.Pool{
		New: func() any {
			cbuf, err := newCircbuf(s.readBufferSize)
			if err != nil {
				panic(err)
			}

			return &rbuf{
				b:       cbuf,
				m:       make([]byte, 0, s.readBufferSize),
				initCap: s.readBufferSize,
				maxCap:  maxReadPooledCap,
			}
		},
	}

	maxWritePooledCap := s.writeBufferSize * 4
	if maxWritePooledCap < 64*1024 {
		maxWritePooledCap = 64 * 1024
	}

	s.wbuffers = sync.Pool{
		New: func() any {
			return &outbuf{
				b:       make([]byte, 0, s.writeBufferSize),
				initCap: s.writeBufferSize,
				maxCap:  maxWritePooledCap,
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

	boundPort := port

	for i := 0; i < len(s.listeners); i++ {
		listenFd, localAddr, err := listenSocket(boundPort)
		if err != nil {
			cleanup(s.listeners[:i])
			return err
		}

		if boundPort == 0 {
			if ta, ok := localAddr.(*net.TCPAddr); ok {
				boundPort = ta.Port
			}
		}

		epfd, err := unix.EpollCreate1(unix.EPOLL_CLOEXEC)
		if err != nil {
			_ = unix.Close(listenFd)
			cleanup(s.listeners[:i])
			return err
		}

		wakefd, err := unix.Eventfd(0, unix.EFD_NONBLOCK|unix.EFD_CLOEXEC)
		if err != nil {
			_ = unix.Close(epfd)
			_ = unix.Close(listenFd)
			cleanup(s.listeners[:i])
			return err
		}

		err = unix.EpollCtl(epfd, syscall.EPOLL_CTL_ADD, wakefd, &unix.EpollEvent{
			Events: unix.EPOLLIN,
			Fd:     int32(wakefd),
		})
		if err != nil {
			_ = unix.Close(wakefd)
			_ = unix.Close(epfd)
			_ = unix.Close(listenFd)
			cleanup(s.listeners[:i])
			return err
		}

		err = unix.EpollCtl(epfd, syscall.EPOLL_CTL_ADD, listenFd, &unix.EpollEvent{
			Events: unix.EPOLLIN,
			Fd:     int32(listenFd),
		})
		if err != nil {
			_ = unix.Close(wakefd)
			_ = unix.Close(epfd)
			_ = unix.Close(listenFd)
			cleanup(s.listeners[:i])
			return err
		}

		l := newListener(
			i,
			epfd,
			listenFd,
			wakefd,
			localAddr,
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
	}

	return nil
}

// Close closes all listeners and their active connections.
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

func listenSocket(port int) (int, net.Addr, error) {
	fd, err := unix.Socket(unix.AF_INET6, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err == nil {
		// Allow dual-stack IPv4+IPv6 connections on the same socket.
		if serr := unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 0); serr == nil {
			if err = configureAndListen(fd, &unix.SockaddrInet6{Port: port}); err == nil {
				sa, _ := unix.Getsockname(fd)
				return fd, sockaddrToTCPAddr(sa), nil
			}
			_ = unix.Close(fd)
			return -1, nil, err
		}
		_ = unix.Close(fd)
	}

	// Fallback to IPv4 if IPv6 or dual-stack is unavailable.
	fd, err = unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, nil, err
	}

	if err = configureAndListen(fd, &unix.SockaddrInet4{Port: port}); err != nil {
		_ = unix.Close(fd)
		return -1, nil, err
	}

	sa, _ := unix.Getsockname(fd)
	return fd, sockaddrToTCPAddr(sa), nil
}

func configureAndListen(fd int, sa unix.Sockaddr) error {
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); err != nil {
		return err
	}
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEPORT, 1); err != nil {
		return err
	}
	if err := unix.Bind(fd, sa); err != nil {
		return err
	}
	return unix.Listen(fd, unix.SOMAXCONN)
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

	h := r.Header

	if xff := h.Get("X-Forwarded-For"); xff != "" {
		conn.xforwardedfor = &xff
	}

	if !r.ProtoAtLeast(1, 1) {
		return writeHeader(
			conn,
			http.StatusUpgradeRequired,
			errors.New("unsupported client http version"),
		)
	}

	if r.Method != http.MethodGet {
		return writeHeader(
			conn,
			http.StatusUpgradeRequired,
			errors.New("unsupported http method"),
		)
	}

	if !headerHasToken(h, "Connection", "upgrade") || !headerHasToken(h, "Upgrade", "websocket") {
		return writeHeader(
			conn,
			http.StatusUpgradeRequired,
			errors.New("invalid upgrade headers"),
		)
	}

	socketKey, err := enc.DecodeString(h.Get("Sec-WebSocket-Key"))
	if err != nil {
		return writeHeader(
			conn,
			http.StatusUpgradeRequired,
			errors.New("invalid Sec-Websocket-Key base64"),
		)
	}

	if len(socketKey) != 16 {
		return writeHeader(
			conn,
			http.StatusUpgradeRequired,
			errors.New("invalid Sec-Websocket-Key base64 length"),
		)
	}

	if h.Get("Sec-WebSocket-Version") != "13" {
		var resp [128]byte
		b := append(resp[:0], "HTTP/1.1 426 Upgrade Required\r\nSec-WebSocket-Version: 13\r\n\r\n"...)
		_ = conn.writeHandshake(b, false)
		return errors.New("invalid Sec-Websocket-Version")
	}

	if checkOrigin != nil {
		if !checkOrigin(r) {
			return writeHeader(
				conn,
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
					conn,
					http.StatusForbidden,
					errors.New("invalid Origin header"),
				)
			}

			if !strings.EqualFold(o.Host, r.Host) {
				return writeHeader(
					conn,
					http.StatusForbidden,
					errors.New("origin header does not match hostname"),
				)
			}
		}
	}

	// https://datatracker.ietf.org/doc/html/rfc6455#section-4.2.2
	sh := sha1.New()
	sh.Write([]byte(h.Get("Sec-WebSocket-Key")))
	sh.Write(wsAcceptID)

	var sum [sha1.Size]byte
	sh.Sum(sum[:0])

	var acceptBuf [28]byte
	enc.Encode(acceptBuf[:], sum[:])

	var resp [160]byte
	b := append(resp[:0], "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "...)
	b = append(b, acceptBuf[:]...)
	b = append(b, "\r\n\r\n"...)

	return conn.writeHandshake(b, true)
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

func writeHeader(conn *Conn, status int, err error) error {
	resp := fmt.Sprintf("HTTP/1.1 %d %s\r\n\r\n", status, http.StatusText(status))
	_ = conn.writeHandshake([]byte(resp), false)
	return err
}
