package wsev

import (
	"bytes"
	"runtime"
	"strconv"
	"testing"
	"time"
)

func goroutineID() uint64 {
	var b [64]byte
	n := runtime.Stack(b[:], false)
	f := bytes.Fields(b[:n])
	id, _ := strconv.ParseUint(string(f[1]), 10, 64)
	return id
}

func TestRemoteCloseNotifiesDisconnectOnTheOwningListener(t *testing.T) {
	type opened struct {
		conn      *Conn
		goroutine uint64
	}

	opench := make(chan opened, 1)
	closech := make(chan uint64, 1)

	s := New(
		&Handler{
			OnConnect: func(conn *Conn) {
				opench <- opened{conn: conn, goroutine: goroutineID()}
			},
			OnDisconnect: func(conn *Conn, err error) {
				closech <- goroutineID()
			},
		},
		WithListeners(1),
		WithReadDeadline(5*time.Second),
	)

	port, address := nexttestport()
	RequireNil(t, s.Serve(port))
	defer s.Close()

	conn, _ := testconn(t, address)
	defer conn.Close()

	var o opened
	select {
	case o = <-opench:
	case <-time.After(time.Second):
		t.Fatal("connection was not opened")
	}

	RequireEqual(t, 0, o.conn.ListenerID())
	RequireNil(t, o.conn.Close())

	select {
	case g := <-closech:
		RequireEqual(t, o.goroutine, g)
	case <-time.After(time.Second):
		t.Fatal("disconnect was not delivered")
	}
}
