package wsev

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"
	"unsafe"
)

func testGoroutineID() uint64 {
	var b [64]byte
	n := runtime.Stack(b[:], false)
	f := bytes.Fields(b[:n])
	id, _ := strconv.ParseUint(string(f[1]), 10, 64)
	return id
}

func TestListenerAffinityAcrossAllDisconnectPaths(t *testing.T) {
	type connInfo struct {
		conn       *Conn
		listenerID int
		gid        uint64
	}

	var mu sync.Mutex
	opened := make(map[*Conn]connInfo)
	msgGIDs := make(map[*Conn]uint64)
	closed := make(map[*Conn]uint64)
	openCh := make(chan connInfo, 8)
	closeCh := make(chan *Conn, 8)

	s := New(
		&Handler{
			OnConnect: func(conn *Conn) {
				info := connInfo{
					conn:       conn,
					listenerID: conn.ListenerID(),
					gid:        testGoroutineID(),
				}
				mu.Lock()
				opened[conn] = info
				mu.Unlock()
				openCh <- info
			},
			OnBinary: func(conn *Conn, msg []byte) {
				mu.Lock()
				msgGIDs[conn] = testGoroutineID()
				mu.Unlock()
				_, _ = conn.Write(msg)
			},
			OnDisconnect: func(conn *Conn, err error) {
				mu.Lock()
				closed[conn] = testGoroutineID()
				mu.Unlock()
				closeCh <- conn
			},
		},
		WithListeners(4),
		WithReadDeadline(400*time.Millisecond),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))

	// 1. External conn.Close()
	c1, _ := testconn(t, address)
	defer c1.Close()
	info1, err := timeoutValue(openCh, time.Second)
	RequireNil(t, err)
	RequireTrue(t, info1.listenerID >= 0 && info1.listenerID < 4)

	_, err = c1.Write(maskedFrame(opBinary, true, []byte("hello")))
	RequireNil(t, err)
	time.Sleep(15 * time.Millisecond)

	RequireNil(t, info1.conn.Close())
	_, err = timeoutValue(closeCh, time.Second)
	RequireNil(t, err)

	// 2. External conn.CloseWith(..., true)
	c2, _ := testconn(t, address)
	defer c2.Close()
	info2, err := timeoutValue(openCh, time.Second)
	RequireNil(t, err)
	RequireNil(t, info2.conn.CloseWith(CloseStatusNormalClosure, "bye", true))
	_, err = timeoutValue(closeCh, time.Second)
	RequireNil(t, err)

	// 3. Idle timeout disconnect
	c3, _ := testconn(t, address)
	defer c3.Close()
	info3, err := timeoutValue(openCh, time.Second)
	RequireNil(t, err)
	_, err = timeoutValue(closeCh, 2*time.Second)
	RequireNil(t, err)

	// 4. Server.Close() shutdown disconnect
	c4, _ := testconn(t, address)
	defer c4.Close()
	info4, err := timeoutValue(openCh, time.Second)
	RequireNil(t, err)

	RequireNil(t, s.Close())
	_, err = timeoutValue(closeCh, time.Second)
	RequireNil(t, err)

	mu.Lock()
	defer mu.Unlock()

	for _, info := range []connInfo{*info1, *info2, *info3, *info4} {
		dgid, ok := closed[info.conn]
		RequireTrue(t, ok)
		RequireEqual(t, info.gid, dgid)
	}

	mgid, ok := msgGIDs[info1.conn]
	RequireTrue(t, ok)
	RequireEqual(t, info1.gid, mgid)
}

func TestSlowClientDoesNotBlockHealthyClientOnSameListener(t *testing.T) {
	openCh := make(chan *Conn, 2)
	disconnectCh := make(chan *Conn, 2)

	s := New(
		&Handler{
			OnConnect: func(conn *Conn) {
				openCh <- conn
			},
			OnBinary: func(conn *Conn, msg []byte) {
				_, _ = conn.Write(msg)
			},
			OnDisconnect: func(conn *Conn, err error) {
				disconnectCh <- conn
			},
		},
		WithListeners(1),
		WithWriteDeadline(300*time.Millisecond),
		WithReadDeadline(5*time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	// Stalled client connects and never reads.
	stalledClient, _ := testconn(t, address)
	defer stalledClient.Close()
	stalledConn, err := timeoutValue(openCh, time.Second)
	RequireNil(t, err)

	// Healthy client connects on the same listener.
	healthyClient, healthyRB := testconn(t, address)
	defer healthyClient.Close()
	_, err = timeoutValue(openCh, time.Second)
	RequireNil(t, err)

	// Fill the stalled client's socket send buffer so it arms EPOLLOUT.
	chunk := bytes.Repeat([]byte{'S'}, 64*1024)
	go func() {
		for i := 0; i < 128; i++ {
			if _, err := (*stalledConn).Write(chunk); err != nil {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()

	// Healthy client must continue echoing with low latency while stalled client is blocked.
	payload := []byte("fast-echo")
	codec := newCodec()
	buf, err := newCircbuf(4096)
	RequireNil(t, err)

	for i := 0; i < 10; i++ {
		start := time.Now()
		_, err = healthyClient.Write(maskedFrame(opBinary, true, payload))
		RequireNil(t, err)

		healthyClient.SetReadDeadline(time.Now().Add(time.Second))
		n, err := healthyRB.Read(buf.next())
		RequireNil(t, err)
		RequireNil(t, buf.advanceWrite(n))

		var rh header
		RequireNil(t, codec.ReadHeader(&rh, buf))
		RequireEqual(t, int64(len(payload)), rh.Length)
		got, err := buf.peek(len(payload))
		RequireNil(t, err)
		RequireEqual(t, payload, got)
		RequireNil(t, buf.advanceRead(len(payload)))

		// Must not be stalled by the 300ms write deadline of the slow client.
		RequireTrue(t, time.Since(start) < 150*time.Millisecond)
	}

	// Stalled client eventually disconnects on write deadline / buffer limit.
	closedConn, err := timeoutValue(disconnectCh, 3*time.Second)
	RequireNil(t, err)
	RequireTrue(t, *closedConn == *stalledConn)
}

func TestDefaultFlushHasLowLatency(t *testing.T) {
	s := New(
		&Handler{
			OnBinary: func(conn *Conn, msg []byte) {
				_, _ = conn.Write(msg)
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

	payload := []byte("ping")
	codec := newCodec()
	buf, err := newCircbuf(4096)
	RequireNil(t, err)

	start := time.Now()
	for i := 0; i < 20; i++ {
		_, err = conn.Write(maskedFrame(opBinary, true, payload))
		RequireNil(t, err)

		conn.SetReadDeadline(time.Now().Add(time.Second))
		n, err := rb.Read(buf.next())
		RequireNil(t, err)
		RequireNil(t, buf.advanceWrite(n))

		var rh header
		RequireNil(t, codec.ReadHeader(&rh, buf))
		RequireEqual(t, int64(len(payload)), rh.Length)
		got, err := buf.peek(len(payload))
		RequireNil(t, err)
		RequireEqual(t, payload, got)
		RequireNil(t, buf.advanceRead(len(payload)))
	}

	// With the old 50ms fixed flush timer, 20 sequential echoes took >= 1000ms.
	RequireTrue(t, time.Since(start) < 100*time.Millisecond)
}

func TestConcurrentExternalWritesPreserveFrameIntegrity(t *testing.T) {
	openCh := make(chan *Conn, 1)

	s := New(
		&Handler{
			OnConnect: func(conn *Conn) {
				openCh <- conn
			},
		},
		WithListeners(2),
		WithReadDeadline(5*time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	client, rb := testconn(t, address)
	defer client.Close()

	sc, err := timeoutValue(openCh, time.Second)
	RequireNil(t, err)

	const writers = 4
	const perWriter = 50
	const total = writers * perWriter

	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			var msg [16]byte
			for i := 0; i < perWriter; i++ {
				binary.LittleEndian.PutUint64(msg[:8], uint64(id))
				binary.LittleEndian.PutUint64(msg[8:], uint64(i))
				_, err := (*sc).Write(msg[:])
				if err != nil {
					t.Errorf("write failed: %v", err)
					return
				}
			}
		}(w)
	}

	codec := newCodec()
	buf, err := newCircbuf(16384)
	RequireNil(t, err)

	seen := 0
	client.SetReadDeadline(time.Now().Add(5 * time.Second))
	for seen < total {
		var rh header
		for {
			err = codec.ReadHeader(&rh, buf)
			if err == nil {
				break
			}
			RequireEqual(t, ErrDataNeeded, err)
			n, rerr := rb.Read(buf.next())
			RequireNil(t, rerr)
			RequireNil(t, buf.advanceWrite(n))
		}

		RequireEqual(t, opBinary, rh.OpCode)
		RequireEqual(t, int64(16), rh.Length)

		for buf.buffered() < 16 {
			n, rerr := io.ReadAtLeast(rb, buf.next(), 16-buf.buffered())
			RequireNil(t, rerr)
			RequireNil(t, buf.advanceWrite(n))
		}

		RequireNil(t, buf.advanceRead(16))
		seen++
	}

	wg.Wait()
}

func TestConnAddresses(t *testing.T) {
	openCh := make(chan *Conn, 1)

	s := New(
		&Handler{
			OnConnect: func(conn *Conn) {
				openCh <- conn
			},
		},
		WithListeners(1),
		WithReadDeadline(5*time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	client, _ := testconn(t, address)
	defer client.Close()

	sc, err := timeoutValue(openCh, time.Second)
	RequireNil(t, err)

	la, ok := (*sc).LocalAddr().(*net.TCPAddr)
	RequireTrue(t, ok)
	RequireEqual(t, port, la.Port)

	ra, ok := (*sc).RemoteAddr().(*net.TCPAddr)
	RequireTrue(t, ok)
	RequireTrue(t, ra.Port > 0)
}

func TestStalledWriteHitsWriteDeadlineOnEpollOut(t *testing.T) {
	openCh := make(chan *Conn, 1)
	disconnectCh := make(chan error, 1)

	s := New(
		&Handler{
			OnConnect: func(conn *Conn) {
				openCh <- conn
			},
			OnDisconnect: func(conn *Conn, err error) {
				disconnectCh <- err
			},
		},
		WithListeners(1),
		WithWriteDeadline(200*time.Millisecond),
		WithReadDeadline(5*time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	// Client connects and never reads so a single large write fills the kernel send buffer
	// without hitting the multi-write maxPending cap, exercising the EPOLLOUT writeDeadline path.
	client, _ := testconn(t, address)
	defer client.Close()

	sc, err := timeoutValue(openCh, time.Second)
	RequireNil(t, err)

	big := bytes.Repeat([]byte{'B'}, 8*1024*1024)
	_, err = (*sc).Write(big)
	RequireNil(t, err)

	derr, err := timeoutValue(disconnectCh, 2*time.Second)
	RequireNil(t, err)
	RequireTrue(t, errors.Is(*derr, os.ErrDeadlineExceeded))
}

func TestDelayedFlushDeadlineBatchesWrites(t *testing.T) {
	openCh := make(chan *Conn, 1)

	s := New(
		&Handler{
			OnConnect: func(conn *Conn) {
				openCh <- conn
			},
		},
		WithListeners(1),
		WithWriteBufferDeadline(40*time.Millisecond),
		WithReadDeadline(5*time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	client, rb := testconn(t, address)
	defer client.Close()

	sc, err := timeoutValue(openCh, time.Second)
	RequireNil(t, err)

	start := time.Now()
	_, err = (*sc).Write([]byte("one"))
	RequireNil(t, err)
	_, err = (*sc).Write([]byte("two"))
	RequireNil(t, err)

	// Both frames should arrive together once the delayed flush deadline expires.
	want := []byte{
		0x82, 3, 'o', 'n', 'e',
		0x82, 3, 't', 'w', 'o',
	}
	got := make([]byte, len(want))
	client.SetReadDeadline(time.Now().Add(time.Second))
	_, err = io.ReadFull(rb, got)
	RequireNil(t, err)
	RequireEqual(t, want, got)
	RequireTrue(t, time.Since(start) >= 30*time.Millisecond)
}

func TestConnStructSize(t *testing.T) {
	sz := unsafe.Sizeof(Conn{})
	t.Logf("sizeof(Conn) = %d bytes", sz)
	RequireTrue(t, sz <= 160)
}
