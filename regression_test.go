package wsev

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/purehyperbole/wsev/internal/smap"
	"golang.org/x/sys/unix"
)

func maskedFrame(op opCode, fin bool, payload []byte) []byte {
	mask := [4]byte{1, 2, 3, 4}

	hd, _ := newCodec().BuildHeader(header{
		OpCode: op,
		Fin:    fin,
		Masked: true,
		Mask:   mask,
		Length: int64(len(payload)),
	})

	frame := append([]byte{}, hd...)
	masked := append([]byte{}, payload...)
	cipher(masked, mask, 0)

	return append(frame, masked...)
}

func TestPongDoesNotInterleavePartialFrame(t *testing.T) {
	s := New(
		&Handler{
			OnConnect: func(conn *Conn) {
				conn.Write(bytes.Repeat([]byte{'A'}, 100))
			},
		},
		WithWriteBufferSize(64),
		WithWriteBufferDeadline(500*time.Millisecond),
		WithReadDeadline(5*time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	conn, rb := testconn(t, address)
	defer conn.Close()

	time.Sleep(100 * time.Millisecond)

	_, err := conn.Write(maskedFrame(opPing, true, nil))
	RequireNil(t, err)

	got := make([]byte, 104)
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err = io.ReadFull(rb, got)
	RequireNil(t, err)

	want := append([]byte{0x82, 100}, bytes.Repeat([]byte{'A'}, 100)...)
	want = append(want, 0x8a, 0x00)

	RequireEqual(t, want, got)
}

func TestCloseImmediatelyDoesNotInterleavePartialFrame(t *testing.T) {
	s := New(
		&Handler{
			OnConnect: func(conn *Conn) {
				conn.Write(bytes.Repeat([]byte{'A'}, 100))
				conn.CloseImmediatelyWith(CloseStatusGoingAway, "", false)
			},
		},
		WithWriteBufferSize(64),
		WithWriteBufferDeadline(500*time.Millisecond),
		WithReadDeadline(5*time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	conn, rb := testconn(t, address)
	defer conn.Close()

	got := make([]byte, 106)
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err := io.ReadFull(rb, got)
	RequireNil(t, err)

	want := append([]byte{0x82, 100}, bytes.Repeat([]byte{'A'}, 100)...)
	want = append(want, 0x88, 0x02, 0x03, 0xe9)

	RequireEqual(t, want, got)
}

func TestCloseFromOtherGoroutineDoesNotRaceReader(t *testing.T) {
	var mu sync.Mutex
	var conns []*Conn

	s := New(
		&Handler{
			OnConnect: func(conn *Conn) {
				mu.Lock()
				conns = append(conns, conn)
				mu.Unlock()
			},
		},
		WithReadDeadline(5*time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	var wg sync.WaitGroup

	for i := 0; i < 20; i++ {
		conn, _ := testconn(t, address)
		defer conn.Close()

		wg.Add(1)

		go func() {
			defer wg.Done()

			frame := maskedFrame(opBinary, true, bytes.Repeat([]byte{'x'}, 4000))

			for j := 0; j < 200; j++ {
				_, err := conn.Write(frame[:len(frame)/2])
				if err != nil {
					return
				}

				_, err = conn.Write(frame[len(frame)/2:])
				if err != nil {
					return
				}
			}
		}()
	}

	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	for _, c := range conns {
		go c.CloseWith(CloseStatusGoingAway, "bye", false)
	}
	mu.Unlock()

	time.Sleep(300 * time.Millisecond)
	wg.Wait()
}

func TestStaleTeardownKeepsReusedFd(t *testing.T) {
	epfd, err := unix.EpollCreate1(0)
	RequireNil(t, err)
	defer unix.Close(epfd)

	l := &listener{
		handler: &Handler{},
		conns:   smap.New[int, *Conn](),
	}
	l.fd.Store(int32(epfd))
	l.wakefd.Store(-1)

	stale := &Conn{}
	current := &Conn{}

	l.conns.Store(42, current)

	RequireFalse(t, l.teardown(42, stale, nil))

	v, ok := l.conns.Load(42)
	RequireTrue(t, ok)
	RequireTrue(t, v == current)
}

func TestConnCloseNotifiesDisconnect(t *testing.T) {
	closech := make(chan *testevent, 1)

	s := New(
		&Handler{
			OnMessage: func(conn *Conn, msg []byte) {
				conn.Close()
			},
			OnDisconnect: func(conn *Conn, err error) {
				closech <- &testevent{conn: conn, err: err}
			},
		},
		WithReadDeadline(5*time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	conn, rb := testconn(t, address)
	defer conn.Close()

	_, err := conn.Write(maskedFrame(opBinary, true, []byte("close me")))
	RequireNil(t, err)

	RequireNil(t, timeout(closech, time.Second))

	conn.SetReadDeadline(time.Now().Add(time.Second))
	_, err = rb.ReadByte()
	RequireEqual(t, io.EOF, err)
}

func TestDisconnectCallbackCanUseConn(t *testing.T) {
	closech := make(chan error, 1)

	s := New(
		&Handler{
			OnMessage: func(conn *Conn, msg []byte) {
				go conn.CloseWith(CloseStatusNormalClosure, "", true)
			},
			OnDisconnect: func(conn *Conn, err error) {
				_, werr := conn.Write([]byte("late"))
				closech <- werr
			},
		},
		WithReadDeadline(5*time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	conn, _ := testconn(t, address)
	defer conn.Close()

	_, err := conn.Write(maskedFrame(opBinary, true, []byte("bye")))
	RequireNil(t, err)

	werr, err := timeoutValue(closech, time.Second)
	RequireNil(t, err)
	RequireEqual(t, ErrConnectionAlreadyClosed, *werr)
}

func TestWriteToStalledClientTimesOut(t *testing.T) {
	errch := make(chan error, 1)

	s := New(
		&Handler{
			OnConnect: func(conn *Conn) {
				go func() {
					payload := bytes.Repeat([]byte{'x'}, 1024)

					for {
						_, err := conn.Write(payload)
						if err != nil {
							errch <- err
							return
						}
					}
				}()
			},
		},
		WithWriteDeadline(200*time.Millisecond),
		WithReadDeadline(time.Minute),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	conn, _ := testconn(t, address)
	defer conn.Close()

	_, err := timeoutValue(errch, 5*time.Second)
	RequireNil(t, err)
}

func TestFailedWriteClosesConnection(t *testing.T) {
	closech := make(chan error, 1)

	s := New(
		&Handler{
			OnConnect: func(conn *Conn) {
				go func() {
					payload := bytes.Repeat([]byte{'x'}, 1<<16)

					for {
						_, err := conn.Write(payload)
						if err != nil {
							return
						}
					}
				}()
			},
			OnDisconnect: func(conn *Conn, err error) {
				closech <- err
			},
		},
		WithWriteDeadline(200*time.Millisecond),
		WithReadDeadline(time.Minute),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	conn, _ := testconn(t, address)
	defer conn.Close()

	derr, err := timeoutValue(closech, 5*time.Second)
	RequireNil(t, err)
	RequireNotNil(t, *derr)
}

func TestOversizedMessageRejected(t *testing.T) {
	for _, fragmented := range []bool{false, true} {
		s := New(
			&Handler{},
			WithMaxMessageSize(1024),
			WithReadDeadline(5*time.Second),
		)

		port, address := nexttestport()
		RequireNil(t, s.Serve(port))

		conn, rb := testconn(t, address)

		if fragmented {
			chunk := bytes.Repeat([]byte{'x'}, 600)
			conn.Write(maskedFrame(opBinary, false, chunk))
			conn.Write(maskedFrame(opContinuation, true, chunk))
		} else {
			hd, _ := newCodec().BuildHeader(header{
				OpCode: opBinary,
				Fin:    true,
				Masked: true,
				Length: 1 << 40,
			})
			conn.Write(hd)
			conn.Write(make([]byte, 4096))
		}

		got := make([]byte, 4)
		conn.SetReadDeadline(time.Now().Add(time.Second))
		_, err := io.ReadFull(rb, got)
		RequireNil(t, err)
		RequireEqual(t, byte(0x88), got[0])
		RequireEqual(t, []byte{0x03, 0xf1}, got[2:4])

		conn.Close()
		s.Close()
	}
}

func TestOversizedFragmentOverflowRejected(t *testing.T) {
	s := New(
		&Handler{},
		WithListeners(1),
		WithMaxMessageSize(1024),
		WithReadDeadline(5*time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	conn, rb := testconn(t, address)
	defer conn.Close()

	_, err := conn.Write(maskedFrame(opBinary, false, []byte{'a'}))
	RequireNil(t, err)

	hd, err := newCodec().BuildHeader(header{
		OpCode: opContinuation,
		Fin:    true,
		Masked: true,
		Length: math.MaxInt64,
	})
	RequireNil(t, err)

	_, err = conn.Write(hd)
	RequireNil(t, err)
	_, err = conn.Write(make([]byte, 64))
	RequireNil(t, err)

	got := make([]byte, 4)
	conn.SetReadDeadline(time.Now().Add(time.Second))
	_, err = io.ReadFull(rb, got)
	RequireNil(t, err)
	RequireEqual(t, byte(0x88), got[0])
	RequireEqual(t, []byte{0x03, 0xf1}, got[2:4])
}

func TestIdleConnectionPurgedUnderLoad(t *testing.T) {
	var idle *Conn

	opench := make(chan *Conn, 2)
	closech := make(chan *Conn, 2)

	s := New(
		&Handler{
			OnConnect: func(conn *Conn) {
				opench <- conn
			},
			OnDisconnect: func(conn *Conn, err error) {
				closech <- conn
			},
		},
		WithListeners(1),
		WithReadDeadline(time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	busy, _ := testconn(t, address)
	defer busy.Close()
	<-opench

	quiet, _ := testconn(t, address)
	defer quiet.Close()
	idle = <-opench

	stop := make(chan struct{})
	defer close(stop)

	go func() {
		frame := maskedFrame(opBinary, true, []byte("x"))

		for {
			select {
			case <-stop:
				return
			default:
			}

			if _, err := busy.Write(frame); err != nil {
				return
			}

			time.Sleep(time.Millisecond)
		}
	}()

	select {
	case c := <-closech:
		RequireTrue(t, c == idle)
	case <-time.After(5 * time.Second):
		t.Fatal("idle connection was never purged while another connection was busy")
	}
}

type flakyListener struct {
	net.Listener
	failures int
	calls    int
}

func (f *flakyListener) Accept() (net.Conn, error) {
	f.calls++

	if f.calls <= f.failures {
		return nil, syscall.EMFILE
	}

	return nil, net.ErrClosed
}

func TestAcceptSurvivesTransientErrors(t *testing.T) {
	var errs []error
	var fatal bool

	s := New(&Handler{
		OnError: func(err error, isFatal bool) {
			errs = append(errs, err)
			fatal = fatal || isFatal
		},
	})

	fl := &flakyListener{failures: 3}

	done := make(chan struct{})

	go func() {
		s.accept(&listener{socket: fl})
		close(done)
	}()

	RequireNil(t, timeout(done, 2*time.Second))
	RequireEqual(t, 4, fl.calls)
	RequireEqual(t, 3, len(errs))
	RequireFalse(t, fatal)
}

func TestHandshakeAcceptsConnectionTokenList(t *testing.T) {
	s := New(&Handler{}, WithReadDeadline(5*time.Second))

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	conn, err := net.Dial("tcp", address)
	RequireNil(t, err)
	defer conn.Close()

	fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: %s\r\nConnection: keep-alive, Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: %s\r\n\r\n", address, enc.EncodeToString(make([]byte, 16)))

	conn.SetReadDeadline(time.Now().Add(time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	RequireNil(t, err)
	RequireEqual(t, http.StatusSwitchingProtocols, resp.StatusCode)
}

func TestHandshakeSplitAcrossSegments(t *testing.T) {
	msgch := make(chan []byte, 1)

	s := New(
		&Handler{
			OnMessage: func(conn *Conn, msg []byte) {
				msgch <- append([]byte{}, msg...)
			},
		},
		WithReadDeadline(5*time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	conn, err := net.Dial("tcp", address)
	RequireNil(t, err)
	defer conn.Close()

	conn.(*net.TCPConn).SetNoDelay(true)

	request := fmt.Sprintf("GET / HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: %s\r\n\r\n", address, enc.EncodeToString(make([]byte, 16)))

	_, err = conn.Write([]byte(request[:20]))
	RequireNil(t, err)

	time.Sleep(50 * time.Millisecond)

	_, err = conn.Write(append([]byte(request[20:]), maskedFrame(opBinary, true, []byte("pipelined"))...))
	RequireNil(t, err)

	conn.SetReadDeadline(time.Now().Add(time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	RequireNil(t, err)
	RequireEqual(t, http.StatusSwitchingProtocols, resp.StatusCode)

	msg, err := timeoutValue(msgch, time.Second)
	RequireNil(t, err)
	RequireEqual(t, []byte("pipelined"), *msg)
}

func TestUTF8SplitAcrossFragments(t *testing.T) {
	msgch := make(chan string, 1)

	s := New(
		&Handler{
			OnText: func(conn *Conn, msg string) {
				msgch <- msg
			},
		},
		WithReadDeadline(5*time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	conn, _ := testconn(t, address)
	defer conn.Close()

	euro := []byte("€")

	_, err := conn.Write(maskedFrame(opText, false, euro[:1]))
	RequireNil(t, err)

	_, err = conn.Write(maskedFrame(opContinuation, true, euro[1:]))
	RequireNil(t, err)

	msg, err := timeoutValue(msgch, time.Second)
	RequireNil(t, err)
	RequireEqual(t, "€", *msg)
}

func TestInvalidUTF8MessageRejected(t *testing.T) {
	s := New(&Handler{OnText: func(conn *Conn, msg string) {}}, WithReadDeadline(5*time.Second))

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	conn, rb := testconn(t, address)
	defer conn.Close()

	euro := []byte("€")

	_, err := conn.Write(maskedFrame(opText, false, euro[:1]))
	RequireNil(t, err)

	_, err = conn.Write(maskedFrame(opContinuation, true, []byte{'x'}))
	RequireNil(t, err)

	got := make([]byte, 4)
	conn.SetReadDeadline(time.Now().Add(time.Second))
	_, err = io.ReadFull(rb, got)
	RequireNil(t, err)
	RequireEqual(t, byte(0x88), got[0])
	RequireEqual(t, []byte{0x03, 0xef}, got[2:4])
}

func TestUnmaskedClientFrameRejected(t *testing.T) {
	msgch := make(chan []byte, 1)

	s := New(
		&Handler{
			OnMessage: func(conn *Conn, msg []byte) {
				msgch <- msg
			},
		},
		WithReadDeadline(5*time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	conn, rb := testconn(t, address)
	defer conn.Close()

	RequireNil(t, newCodec().WriteHeader(conn, header{OpCode: opBinary, Fin: true, Length: 2}))
	_, err := conn.Write([]byte("hi"))
	RequireNil(t, err)

	got := make([]byte, 4)
	conn.SetReadDeadline(time.Now().Add(time.Second))
	_, err = io.ReadFull(rb, got)
	RequireNil(t, err)
	RequireEqual(t, byte(0x88), got[0])
	RequireEqual(t, []byte{0x03, 0xea}, got[2:4])

	select {
	case <-msgch:
		t.Fatal("unmasked frame was delivered to the handler")
	default:
	}
}

func TestReservedCloseCodeRejected(t *testing.T) {
	s := New(&Handler{}, WithReadDeadline(5*time.Second))

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	conn, rb := testconn(t, address)
	defer conn.Close()

	_, err := conn.Write(maskedFrame(opClose, true, []byte{0x03, 0xf7}))
	RequireNil(t, err)

	got := make([]byte, 4)
	conn.SetReadDeadline(time.Now().Add(time.Second))
	_, err = io.ReadFull(rb, got)
	RequireNil(t, err)
	RequireEqual(t, byte(0x88), got[0])
	RequireEqual(t, []byte{0x03, 0xea}, got[2:4])
}

func TestServerCloseClosesConnections(t *testing.T) {
	var mu sync.Mutex
	var fatal bool

	s := New(
		&Handler{
			OnError: func(err error, isFatal bool) {
				mu.Lock()
				fatal = fatal || isFatal
				mu.Unlock()
			},
		},
		WithReadDeadline(time.Minute),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))

	conn, rb := testconn(t, address)
	defer conn.Close()

	RequireNil(t, s.Close())

	conn.SetReadDeadline(time.Now().Add(time.Second))
	_, err := rb.ReadByte()
	RequireEqual(t, io.EOF, err)

	time.Sleep(100 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	RequireFalse(t, fatal)
}

func TestConcurrentCloseAndReadDoesNotTouchReusedFd(t *testing.T) {
	var mu sync.Mutex
	var conns []*Conn

	s := New(
		&Handler{
			OnConnect: func(conn *Conn) {
				mu.Lock()
				conns = append(conns, conn)
				mu.Unlock()
			},
		},
		WithListeners(1),
		WithReadDeadline(5*time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		conn, _ := testconn(t, address)
		defer conn.Close()

		wg.Add(1)
		go func(c net.Conn) {
			defer wg.Done()
			frame := maskedFrame(opBinary, true, []byte("ping"))
			for j := 0; j < 100; j++ {
				if _, err := c.Write(frame); err != nil {
					return
				}
			}
		}(conn)
	}

	time.Sleep(30 * time.Millisecond)

	mu.Lock()
	for _, c := range conns {
		go c.Close()
		go c.CloseWith(CloseStatusGoingAway, "bye", true)
	}
	mu.Unlock()

	wg.Wait()
}

func TestStreamingClientDoesNotStarveOtherConnections(t *testing.T) {
	echoch := make(chan []byte, 4)

	s := New(
		&Handler{
			OnBinary: func(conn *Conn, msg []byte) {
				if bytes.Equal(msg, []byte("probe")) {
					echoch <- append([]byte{}, msg...)
				}
			},
		},
		WithListeners(1),
		WithReadDeadline(5*time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	flooder, _ := testconn(t, address)
	defer flooder.Close()

	probe, _ := testconn(t, address)
	defer probe.Close()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		big := maskedFrame(opBinary, true, bytes.Repeat([]byte{'Z'}, 32*1024))
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := flooder.Write(big); err != nil {
				return
			}
		}
	}()

	time.Sleep(20 * time.Millisecond)

	for i := 0; i < 3; i++ {
		_, err := probe.Write(maskedFrame(opBinary, true, []byte("probe")))
		RequireNil(t, err)

		got, err := timeoutValue(echoch, 2*time.Second)
		RequireNil(t, err)
		RequireEqual(t, []byte("probe"), *got)
	}

	close(stop)
	flooder.Close()
	wg.Wait()
}

func TestPollHupDoesNotDropFinalMessage(t *testing.T) {
	msgch := make(chan []byte, 1)

	s := New(
		&Handler{
			OnBinary: func(conn *Conn, msg []byte) {
				msgch <- append([]byte{}, msg...)
			},
		},
		WithListeners(1),
		WithReadDeadline(5*time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	conn, _ := testconn(t, address)

	payload := []byte("final-message-before-close")
	_, err := conn.Write(maskedFrame(opBinary, true, payload))
	RequireNil(t, err)
	RequireNil(t, conn.Close())

	got, err := timeoutValue(msgch, time.Second)
	RequireNil(t, err)
	RequireEqual(t, payload, *got)
}

func TestReadBufferReleasedOnClientCloseAndExternalClose(t *testing.T) {
	opench := make(chan *Conn, 2)
	closech := make(chan *Conn, 2)

	s := New(
		&Handler{
			OnConnect: func(conn *Conn) {
				opench <- conn
			},
			OnDisconnect: func(conn *Conn, err error) {
				closech <- conn
			},
		},
		WithListeners(1),
		WithEpollWaitDuration(5*time.Millisecond),
		WithReadDeadline(5*time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	// 1. Client sends a Close frame with a valid 2-byte status code (1000).
	c1, _ := testconn(t, address)
	defer c1.Close()
	sc1, err := timeoutValue(opench, time.Second)
	RequireNil(t, err)

	_, err = c1.Write(maskedFrame(opClose, true, []byte{0x03, 0xe8}))
	RequireNil(t, err)

	_, err = timeoutValue(closech, time.Second)
	RequireNil(t, err)

	time.Sleep(30 * time.Millisecond)
	RequireFalse(t, (*sc1).hasreadbuf.Load())

	// 2. Client sends a partial frame so readbuf stays held, then server calls Close() externally.
	c2, _ := testconn(t, address)
	defer c2.Close()
	sc2, err := timeoutValue(opench, time.Second)
	RequireNil(t, err)

	partial := maskedFrame(opBinary, true, bytes.Repeat([]byte{'A'}, 100))
	_, err = c2.Write(partial[:20])
	RequireNil(t, err)

	time.Sleep(30 * time.Millisecond)
	RequireTrue(t, (*sc2).hasreadbuf.Load())

	RequireNil(t, (*sc2).Close())

	deadline := time.Now().Add(time.Second)
	for (*sc2).hasreadbuf.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	RequireFalse(t, (*sc2).hasreadbuf.Load())
}

func TestOversizedMessageBufferCapacityNotRetained(t *testing.T) {
	msgch := make(chan int, 1)

	s := New(
		&Handler{
			OnBinary: func(conn *Conn, msg []byte) {
				msgch <- len(msg)
			},
		},
		WithListeners(1),
		WithReadBufferSize(4096),
		WithReadDeadline(5*time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	conn, _ := testconn(t, address)
	defer conn.Close()

	big := bytes.Repeat([]byte{'X'}, 256*1024)
	_, err := conn.Write(maskedFrame(opBinary, true, big))
	RequireNil(t, err)

	n, err := timeoutValue(msgch, 2*time.Second)
	RequireNil(t, err)
	RequireEqual(t, len(big), *n)

	rb := s.rbuffers.Get().(*rbuf)
	defer s.rbuffers.Put(rb)
	RequireTrue(t, rb.m.Cap() <= rb.maxCap)
}

func TestClosingHandshakeCompletesCleanly(t *testing.T) {
	opench := make(chan *Conn, 1)
	closech := make(chan error, 1)

	s := New(
		&Handler{
			OnConnect: func(conn *Conn) {
				opench <- conn
			},
			OnDisconnect: func(conn *Conn, err error) {
				closech <- err
			},
		},
		WithListeners(1),
		WithReadDeadline(5*time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	conn, rb := testconn(t, address)
	defer conn.Close()

	sc, err := timeoutValue(opench, time.Second)
	RequireNil(t, err)

	// Initiate closing handshake without disconnecting yet.
	RequireNil(t, (*sc).CloseWith(CloseStatusNormalClosure, "goodbye", false))

	// Read server's Close frame.
	got := make([]byte, 2+2+len("goodbye"))
	conn.SetReadDeadline(time.Now().Add(time.Second))
	_, err = io.ReadFull(rb, got)
	RequireNil(t, err)
	RequireEqual(t, byte(0x88), got[0])
	RequireEqual(t, []byte{0x03, 0xe8}, got[2:4])

	// Peer sends a data frame (must be ignored) followed by its Close reply.
	_, err = conn.Write(maskedFrame(opBinary, true, []byte("ignored")))
	RequireNil(t, err)
	_, err = conn.Write(maskedFrame(opClose, true, []byte{0x03, 0xe8}))
	RequireNil(t, err)

	derr, err := timeoutValue(closech, time.Second)
	RequireNil(t, err)
	RequireNil(t, *derr)
}

func TestIdleTimeoutReportsErrorAndValidCloseCode(t *testing.T) {
	closech := make(chan error, 1)

	s := New(
		&Handler{
			OnDisconnect: func(conn *Conn, err error) {
				closech <- err
			},
		},
		WithListeners(1),
		WithReadDeadline(time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	conn, rb := testconn(t, address)
	defer conn.Close()

	got := make([]byte, 4)
	conn.SetReadDeadline(time.Now().Add(4 * time.Second))
	_, err := io.ReadFull(rb, got)
	RequireNil(t, err)
	RequireEqual(t, byte(0x88), got[0])
	// Must not send forbidden 1006 (0x03 0xee); sends 1001 Going Away (0x03 0xe9).
	RequireEqual(t, []byte{0x03, 0xe9}, got[2:4])

	derr, err := timeoutValue(closech, 2*time.Second)
	RequireNil(t, err)
	RequireEqual(t, ErrConnectionTimeout, *derr)
}

func TestCloseReasonTruncatedToControlLimit(t *testing.T) {
	opench := make(chan *Conn, 1)

	s := New(
		&Handler{
			OnConnect: func(conn *Conn) {
				opench <- conn
			},
		},
		WithListeners(1),
		WithReadDeadline(5*time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	conn, rb := testconn(t, address)
	defer conn.Close()

	sc, err := timeoutValue(opench, time.Second)
	RequireNil(t, err)

	// 50 three-byte UTF-8 runes = 150 bytes > 123 byte limit.
	longReason := string(bytes.Repeat([]byte("€"), 50))
	RequireNil(t, (*sc).CloseWith(CloseStatusNormalClosure, longReason, true))

	hdr := make([]byte, 2)
	conn.SetReadDeadline(time.Now().Add(time.Second))
	_, err = io.ReadFull(rb, hdr)
	RequireNil(t, err)
	RequireEqual(t, byte(0x88), hdr[0])
	RequireTrue(t, hdr[1] <= 125)

	payload := make([]byte, hdr[1])
	_, err = io.ReadFull(rb, payload)
	RequireNil(t, err)
	RequireTrue(t, utf8.Valid(payload[2:]))
}

func TestServerLifecycleAndOptionsValidation(t *testing.T) {
	// Close before Serve must not panic.
	s := New(nil, WithListeners(1))
	RequireNil(t, s.Close())

	// Invalid options return errors from Serve instead of panicking later.
	RequireNotNil(t, New(nil, WithListeners(0)).Serve(0))
	RequireNotNil(t, New(nil, WithListeners(1), WithEpollEventSize(0)).Serve(0))
	RequireNotNil(t, New(nil, WithListeners(1), WithReadBufferSize(123)).Serve(0))

	// Close wakes a listener with a long epollWaitDuration immediately.
	s = New(nil, WithListeners(1), WithEpollWaitDuration(10*time.Second))
	port, _ := nexttestport()
	RequireNil(t, s.Serve(port))

	start := time.Now()
	RequireNil(t, s.Close())
	RequireTrue(t, time.Since(start) < time.Second)

	// Calling Close a second time is safe.
	RequireNil(t, s.Close())
}

func TestHandshakeOriginAndVersionHeader(t *testing.T) {
	s := New(
		&Handler{},
		WithListeners(1),
		WithReadDeadline(5*time.Second),
		WithCheckOrigin(func(r *http.Request) bool {
			return r.Header.Get("Origin") == "https://allowed.example"
		}),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	// Allowed cross-origin passes.
	c1, err := net.Dial("tcp", address)
	RequireNil(t, err)
	defer c1.Close()

	fmt.Fprintf(c1, "GET / HTTP/1.1\r\nHost: %s\r\nOrigin: https://allowed.example\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: %s\r\n\r\n", address, enc.EncodeToString(make([]byte, 16)))
	c1.SetReadDeadline(time.Now().Add(time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(c1), nil)
	RequireNil(t, err)
	RequireEqual(t, http.StatusSwitchingProtocols, resp.StatusCode)

	// Unsupported version includes Sec-WebSocket-Version: 13 header per RFC 6455 §4.4.
	c2, err := net.Dial("tcp", address)
	RequireNil(t, err)
	defer c2.Close()

	fmt.Fprintf(c2, "GET / HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 8\r\nSec-WebSocket-Key: %s\r\n\r\n", address, enc.EncodeToString(make([]byte, 16)))
	c2.SetReadDeadline(time.Now().Add(time.Second))
	resp2, err := http.ReadResponse(bufio.NewReader(c2), nil)
	RequireNil(t, err)
	RequireEqual(t, http.StatusUpgradeRequired, resp2.StatusCode)
	RequireEqual(t, "13", resp2.Header.Get("Sec-WebSocket-Version"))
}

func TestConnGetSetConcurrent(t *testing.T) {
	c := &Conn{}
	RequireNil(t, c.Get())

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				if j%3 == 0 {
					c.Set(nil)
				} else if j%2 == 0 {
					c.Set(id)
				} else {
					c.Set("val")
				}
				_ = c.Get()
			}
		}(i)
	}
	wg.Wait()
}

func TestIsValidCloseStatus(t *testing.T) {
	RequireTrue(t, isValidCloseStatus(CloseStatusNormalClosure))
	RequireTrue(t, isValidCloseStatus(CloseStatusTryAgainLater))
	RequireTrue(t, isValidCloseStatus(3000))
	RequireTrue(t, isValidCloseStatus(4999))

	RequireFalse(t, isValidCloseStatus(999))
	RequireFalse(t, isValidCloseStatus(CloseStatusNoStatusReceived))
	RequireFalse(t, isValidCloseStatus(CloseStatusAbnormalClosure))
	RequireFalse(t, isValidCloseStatus(CloseStatusTLSHandshake))
	RequireFalse(t, isValidCloseStatus(2999))
	RequireFalse(t, isValidCloseStatus(5000))
}
