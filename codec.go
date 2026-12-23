package wsev

import (
	"encoding/binary"
	"errors"
	"io"
)

var (
	ErrHeaderLengthMSB        = errors.New("header error: the most significant bit must be 0")
	ErrHeaderLengthUnexpected = errors.New("header error: unexpected payload length bits")
)

const (
	maxHeaderSize = 14
	minHeaderSize = 2

	finBit   = 0x80
	maskBit  = 0x80
	rsvMask  = 0x70
	opMask   = 0x0f
	lenMask  = 0x7f
	len7Max  = int64(125)
	len16Max = int64(0xffff)
	len64Max = int64(0x7fffffffffffffff)
)

// opCode represents a WebSocket frame opcode as defined in RFC 6455 §5.2.
type opCode byte

const (
	opContinuation opCode = 0x0
	opText         opCode = 0x1
	opBinary       opCode = 0x2
	opClose        opCode = 0x8
	opPing         opCode = 0x9
	opPong         opCode = 0xa
)

type CloseStatus uint64

const (
	CloseStatusNormalClosure           CloseStatus = 1000
	CloseStatusGoingAway               CloseStatus = 1001
	CloseStatusProtocolError           CloseStatus = 1002
	CloseStatusUnsupportedData         CloseStatus = 1003
	CloseStatusNoStatusReceived        CloseStatus = 1005
	CloseStatusAbnormalClosure         CloseStatus = 1006
	CloseStatusInvalidFramePayloadData CloseStatus = 1007
	CloseStatusPolicyViolation         CloseStatus = 1008
	CloseStatusMessageTooBig           CloseStatus = 1009
	CloseStatusMandatoryExtension      CloseStatus = 1010
	CloseStatusInternalServerErr       CloseStatus = 1011
	CloseStatusServiceRestart          CloseStatus = 1012
	CloseStatusTryAgainLater           CloseStatus = 1013
	CloseStatusTLSHandshake            CloseStatus = 1015
)

func isValidCloseStatus(code CloseStatus) bool {
	if code >= 3000 && code < 5000 {
		return true
	}

	switch code {
	case CloseStatusNormalClosure,
		CloseStatusGoingAway,
		CloseStatusProtocolError,
		CloseStatusUnsupportedData,
		CloseStatusInvalidFramePayloadData,
		CloseStatusPolicyViolation,
		CloseStatusMessageTooBig,
		CloseStatusMandatoryExtension,
		CloseStatusInternalServerErr,
		CloseStatusServiceRestart,
		CloseStatusTryAgainLater:
		return true
	default:
		return false
	}
}

// header represents a parsed or outbound RFC 6455 WebSocket frame header.
type header struct {
	Fin       bool
	Rsv       byte
	OpCode    opCode
	Masked    bool
	Mask      [4]byte
	Length    int64
	remaining int64
}

func (h *header) isControl() bool {
	return h.OpCode >= opClose && h.OpCode <= opPong
}

func (h *header) isReserved() bool {
	switch h.OpCode {
	case opContinuation, opText, opBinary, opClose, opPing, opPong:
		return false
	default:
		return true
	}
}

func (h *header) reset() {
	*h = header{}
}

// codec reads and writes RFC 6455 frame headers with a reusable scratch buffer.
type codec struct {
	wbts [maxHeaderSize]byte
}

func newCodec() *codec {
	return &codec{}
}

func newWriteCodec() *codec {
	return &codec{}
}

// ReadHeader decodes an RFC 6455 frame header from cb into h without mutating h
// if not enough bytes are buffered yet.
func (c *codec) ReadHeader(h *header, cb *circbuf) error {
	if h.remaining > 0 {
		return nil
	}

	avail := cb.buffered()
	if avail < minHeaderSize {
		return ErrDataNeeded
	}

	b, err := cb.peek(avail)
	if err != nil {
		return err
	}

	b0 := b[0]
	b1 := b[1]
	masked := b1&maskBit != 0
	lenByte := b1 & lenMask

	// Fast path: 7-bit payload length (<= 125 bytes), which covers control frames
	// and small messages in a single branch.
	if lenByte < 126 {
		hdrLen := 2
		var mask [4]byte
		if masked {
			hdrLen = 6
			if len(b) < 6 {
				return ErrDataNeeded
			}
			mask = [4]byte{b[2], b[3], b[4], b[5]}
		}

		h.Fin = b0&finBit != 0
		h.Rsv = (b0 & rsvMask) >> 4
		h.OpCode = opCode(b0 & opMask)
		h.Masked = masked
		h.Mask = mask
		h.Length = int64(lenByte)
		h.remaining = h.Length

		return cb.advanceRead(hdrLen)
	}

	var (
		length int64
		hdrLen int
	)

	if lenByte == 126 {
		hdrLen = 4
		if masked {
			hdrLen = 8
		}
		if len(b) < hdrLen {
			return ErrDataNeeded
		}
		length = int64(binary.BigEndian.Uint16(b[2:4]))
	} else {
		hdrLen = 10
		if masked {
			hdrLen = 14
		}
		if len(b) < hdrLen {
			return ErrDataNeeded
		}
		if b[2]&0x80 != 0 {
			return ErrHeaderLengthMSB
		}
		length = int64(binary.BigEndian.Uint64(b[2:10]))
	}

	h.Fin = b0&finBit != 0
	h.Rsv = (b0 & rsvMask) >> 4
	h.OpCode = opCode(b0 & opMask)
	h.Masked = masked
	if masked {
		off := hdrLen - 4
		h.Mask = [4]byte{b[off], b[off+1], b[off+2], b[off+3]}
	} else {
		h.Mask = [4]byte{}
	}
	h.Length = length
	h.remaining = length

	return cb.advanceRead(hdrLen)
}

// WriteHeader encodes h and writes it to w.
func (c *codec) WriteHeader(w io.Writer, h header) error {
	n, err := encodeHeader(c.wbts[:], h)
	if err != nil {
		return err
	}

	_, err = w.Write(c.wbts[:n])
	return err
}

// BuildHeader encodes h into the codec's internal scratch buffer and returns the slice.
func (c *codec) BuildHeader(h header) ([]byte, error) {
	n, err := encodeHeader(c.wbts[:], h)
	if err != nil {
		return nil, err
	}

	return c.wbts[:n], nil
}

// encodeHeader encodes an RFC 6455 frame header into dst (len(dst) >= maxHeaderSize).
func encodeHeader(dst []byte, h header) (int, error) {
	if h.Length < 0 || h.Length > len64Max {
		return 0, ErrHeaderLengthUnexpected
	}

	b0 := (h.Rsv << 4) | byte(h.OpCode)
	if h.Fin {
		b0 |= finBit
	}
	dst[0] = b0

	var n int
	switch {
	case h.Length <= len7Max:
		dst[1] = byte(h.Length)
		n = 2
	case h.Length <= len16Max:
		dst[1] = 126
		binary.BigEndian.PutUint16(dst[2:4], uint16(h.Length))
		n = 4
	default:
		dst[1] = 127
		binary.BigEndian.PutUint64(dst[2:10], uint64(h.Length))
		n = 10
	}

	if h.Masked {
		dst[1] |= maskBit
		dst[n] = h.Mask[0]
		dst[n+1] = h.Mask[1]
		dst[n+2] = h.Mask[2]
		dst[n+3] = h.Mask[3]
		n += 4
	}

	return n, nil
}
