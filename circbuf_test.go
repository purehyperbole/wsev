package wsev

import (
	"crypto/rand"
	"os"
	"testing"
)

func TestCircbuf(t *testing.T) {
	buf, err := newCircbuf(DefaultBufferSize)
	RequireNil(t, err)

	valueA := make([]byte, 88)
	rand.Read(valueA)

	valueB := make([]byte, 349)
	rand.Read(valueB)

	// check the empty buffer
	next := buf.next()
	RequireEqual(t, DefaultBufferSize, len(next))

	err = buf.read(make([]byte, 1))
	RequireNotNil(t, err)

	// write some data to the buffer
	err = buf.write(valueA)
	RequireNil(t, err)

	buffered := buf.buffered()
	RequireEqual(t, len(valueA), buffered)

	next = buf.next()
	RequireEqual(t, DefaultBufferSize-len(valueA), len(next))

	err = buf.write(valueB)
	RequireNil(t, err)

	buffered = buf.buffered()
	RequireEqual(t, len(valueA)+len(valueB), buffered)

	next = buf.next()
	RequireEqual(t, DefaultBufferSize-(len(valueA)+len(valueB)), len(next))

	// read some data from the buffer
	data := make([]byte, 88)

	err = buf.read(data)
	RequireNil(t, err)
	AssertEqual(t, valueA, data)

	data = make([]byte, 349)

	err = buf.read(data)
	RequireNil(t, err)
	AssertEqual(t, valueB, data)

	buffered = buf.buffered()
	RequireEqual(t, 0, buffered)

	var written int

	// fill the buffer up and overflow it
	for err == nil {
		err = buf.write(valueB)
		written++
	}

	RequireEqual(t, errBufferFull, err)
	RequireFalse(t, buf.full())

	valueC := make([]byte, buf.available())
	rand.Read(valueC)

	err = buf.write(valueC)
	RequireNil(t, err)

	// try and peek some data
	peeked, err := buf.peek(len(valueB))
	RequireNil(t, err)
	AssertEqual(t, valueB, peeked)

	// advance after peeking data
	RequireNil(t, buf.advanceRead(len(peeked)))

	// read all the data again
	for i := 0; i < written-2; i++ {
		err = buf.read(data)
		RequireNil(t, err)
	}

	buffered = buf.buffered()
	next = buf.next()
	RequireEqual(t, len(valueC), buffered)
	RequireEqual(t, DefaultBufferSize-len(valueC), len(next))
}

func TestCircbufFailedCreateDoesNotLeak(t *testing.T) {
	before, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skip("no /proc/self/fd")
	}

	for i := 0; i < 100; i++ {
		_, err := newCircbuf(-os.Getpagesize())
		if err == nil {
			t.Fatal("expected error")
		}
	}

	after, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}

	if len(after) > len(before)+5 {
		t.Fatalf("leaked %d file descriptors", len(after)-len(before))
	}
}

func TestCircbufResetAndExactBoundary(t *testing.T) {
	page := os.Getpagesize()
	buf, err := newCircbuf(page)
	RequireNil(t, err)

	// Fill exact size, read exact size, then wrap and reset repeatedly.
	full := make([]byte, page)
	rand.Read(full)

	for i := 0; i < 10; i++ {
		RequireNil(t, buf.write(full))
		out := make([]byte, page)
		RequireNil(t, buf.read(out))
		AssertEqual(t, full, out)
		RequireEqual(t, 0, buf.head)
		RequireEqual(t, 0, buf.tail)
	}

	// Advance past size boundary so tail > size, then reset and write full page.
	half := full[:page/2]
	RequireNil(t, buf.write(half))
	RequireNil(t, buf.advanceRead(len(half)-100))
	RequireNil(t, buf.write(full[:page-100]))
	RequireTrue(t, buf.tail > buf.size)

	buf.reset()
	RequireEqual(t, 0, buf.head)
	RequireEqual(t, 0, buf.tail)

	RequireNil(t, buf.write(full))
	out := make([]byte, page)
	RequireNil(t, buf.read(out))
	AssertEqual(t, full, out)
}

func TestCircbufDoesNotHoldMemfd(t *testing.T) {
	before, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skip("no /proc/self/fd")
	}

	bufs := make([]*circbuf, 64)
	for i := range bufs {
		bufs[i], err = newCircbuf(os.Getpagesize())
		RequireNil(t, err)
	}

	after, err := os.ReadDir("/proc/self/fd")
	RequireNil(t, err)

	if len(after) > len(before)+5 {
		t.Fatalf("circbuf retained %d file descriptors", len(after)-len(before))
	}

	// Verify buffers remain writable after memfd close.
	data := []byte("hello circbuf")
	for _, b := range bufs {
		RequireNil(t, b.write(data))
		got := make([]byte, len(data))
		RequireNil(t, b.read(got))
		AssertEqual(t, data, got)
	}
}
