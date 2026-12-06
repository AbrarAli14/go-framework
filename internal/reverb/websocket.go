package reverb

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"
)

// The WebSocket protocol, RFC 6455, as a server speaks it: the opening
// handshake, reading the frames a browser sends, and encoding the frames the
// server sends.

// The opcodes of WebSocket frames.
const (
	opContinuation byte = 0x0
	opText         byte = 0x1
	opBinary       byte = 0x2
	opClose        byte = 0x8
	opPing         byte = 0x9
	opPong         byte = 0xA
)

// The status codes a close frame may carry.
const (
	closeProtocolError uint16 = 1002
	closeInvalidData   uint16 = 1007
	closeTooBig        uint16 = 1009
)

// maxHeader is the longest header a frame the server sends can have: two
// bytes, then eight for the payload's length.
const maxHeader = 10

// acceptGUID is the value the handshake's Sec-WebSocket-Accept hashes with the
// client's key.
const acceptGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// handshake checks that r opens a WebSocket, and returns the response that
// accepts it. When r doesn't, handshake answers it and returns false.
func handshake(w http.ResponseWriter, r *http.Request) (string, bool) {
	if !hasToken(r.Header, "Connection", "upgrade") || !hasToken(r.Header, "Upgrade", "websocket") {
		http.Error(w, "Expected a WebSocket upgrade.", http.StatusUpgradeRequired)
		return "", false
	}
	if r.Header.Get("Sec-WebSocket-Version") != "13" {
		w.Header().Set("Sec-WebSocket-Version", "13")
		http.Error(w, "Unsupported WebSocket version.", http.StatusUpgradeRequired)
		return "", false
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if decoded, err := base64.StdEncoding.DecodeString(key); err != nil || len(decoded) != 16 {
		http.Error(w, "Invalid Sec-WebSocket-Key header.", http.StatusBadRequest)
		return "", false
	}

	digest := sha1.Sum([]byte(key + acceptGUID))

	return "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(digest[:]) + "\r\n\r\n", true
}

// hasToken reports whether the comma-separated header name lists token, in
// any case.
func hasToken(header http.Header, name, token string) bool {
	for _, value := range header.Values(name) {
		for item := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(item), token) {
				return true
			}
		}
	}

	return false
}

var (
	// errPeerClosed reports that the browser sent a close frame.
	errPeerClosed = errors.New("the connection sent a close frame")
	// errSilent reports that the browser stayed silent past its ping, or
	// that the server stopped reading it for another reason.
	errSilent = errors.New("the connection stopped being read")
)

// A protocolError is a frame that breaks the WebSocket protocol, which the
// server answers by closing the connection with code.
type protocolError struct{ code uint16 }

func (protocolError) Error() string { return "the connection broke the WebSocket protocol" }

// isTimeout reports whether err is a read or write deadline passing.
func isTimeout(err error) bool {
	timeout, ok := errors.AsType[net.Error](err)

	return ok && timeout.Timeout()
}

// A peer is the connection a frameReader reads for, which answers the
// control frames that arrive between a message's frames and decides what
// happens when the read deadline passes.
type peer interface {
	// ping answers a ping frame with a pong frame carrying payload.
	ping(payload []byte)
	// pong notes a pong frame.
	pong()
	// expired runs when the read deadline passes, even in the middle of a
	// frame, and reports whether to keep reading.
	expired() bool
}

// A frameReader reads the frames a browser sends, which RFC 6455 requires
// clients to mask.
type frameReader struct {
	r    *bufio.Reader
	peer peer
	// limit is the largest message the browser may send, in bytes.
	limit int
	// message holds the message being read, and is reused for the next one.
	message []byte
	scratch [8]byte
	control [125]byte
}

type frameHeader struct {
	fin    bool
	opcode byte
	length int
	mask   [4]byte
}

// next returns the next text or binary message, which stays valid until the
// following call. It hands ping and pong frames to the peer on the way, and
// returns errPeerClosed when the browser closes the connection.
func (f *frameReader) next() ([]byte, error) {
	f.message = f.message[:0]
	var opcode byte
	for {
		header, err := f.header()
		if err != nil {
			return nil, err
		}

		switch header.opcode {
		case opClose, opPing, opPong:
			payload, err := f.payload(header, f.control[:0])
			if err != nil {
				return nil, err
			}
			switch header.opcode {
			case opClose:
				return nil, errPeerClosed
			case opPing:
				f.peer.ping(payload)
			default:
				f.peer.pong()
			}
			continue
		case opContinuation:
			if opcode == 0 {
				return nil, protocolError{closeProtocolError}
			}
		case opText, opBinary:
			if opcode != 0 {
				return nil, protocolError{closeProtocolError}
			}
			opcode = header.opcode
		default:
			return nil, protocolError{closeProtocolError}
		}

		if header.length > f.limit-len(f.message) {
			return nil, protocolError{closeTooBig}
		}
		if f.message, err = f.payload(header, f.message); err != nil {
			return nil, err
		}
		if header.fin {
			if opcode == opText && !utf8.Valid(f.message) {
				return nil, protocolError{closeInvalidData}
			}

			return f.message, nil
		}
	}
}

// readFull fills b, letting the peer decide whether to keep reading each
// time the read deadline passes.
func (f *frameReader) readFull(b []byte) error {
	for {
		n, err := io.ReadFull(f.r, b)
		if err == nil || !isTimeout(err) {
			return err
		}
		if !f.peer.expired() {
			return errSilent
		}
		b = b[n:]
	}
}

func (f *frameReader) header() (frameHeader, error) {
	b := f.scratch[:2]
	if err := f.readFull(b); err != nil {
		return frameHeader{}, err
	}
	header := frameHeader{fin: b[0]&0x80 != 0, opcode: b[0] & 0x0F}
	// No extension was negotiated, so the reserved bits stay clear, and
	// clients must mask what they send.
	if b[0]&0x70 != 0 || b[1]&0x80 == 0 {
		return frameHeader{}, protocolError{closeProtocolError}
	}

	switch length := b[1] & 0x7F; length {
	case 126:
		if err := f.readFull(f.scratch[:2]); err != nil {
			return frameHeader{}, err
		}
		header.length = int(binary.BigEndian.Uint16(f.scratch[:2]))
	case 127:
		if err := f.readFull(f.scratch[:8]); err != nil {
			return frameHeader{}, err
		}
		length := binary.BigEndian.Uint64(f.scratch[:8])
		if length > 1<<62 {
			return frameHeader{}, protocolError{closeProtocolError}
		}
		header.length = int(length)
	default:
		header.length = int(length)
	}
	if header.opcode >= opClose && (!header.fin || header.length > 125) {
		return frameHeader{}, protocolError{closeProtocolError}
	}
	if err := f.readFull(header.mask[:]); err != nil {
		return frameHeader{}, err
	}

	return header, nil
}

// payload reads the frame's payload onto the end of dst, unmasked.
func (f *frameReader) payload(header frameHeader, dst []byte) ([]byte, error) {
	start := len(dst)
	dst = slices.Grow(dst, header.length)[:start+header.length]
	if err := f.readFull(dst[start:]); err != nil {
		return nil, err
	}
	unmask(dst[start:], header.mask)

	return dst, nil
}

// unmask XORs b with the frame's mask, eight bytes at a time.
func unmask(b []byte, mask [4]byte) {
	key := uint64(binary.LittleEndian.Uint32(mask[:]))
	key |= key << 32
	for len(b) >= 8 {
		binary.LittleEndian.PutUint64(b, binary.LittleEndian.Uint64(b)^key)
		b = b[8:]
	}
	for i := range b {
		b[i] ^= mask[i&3]
	}
}

// A frame is a whole WebSocket frame, header and payload, ready to write. The
// server never masks what it sends, so a frame is the same for every
// connection, and a broadcast encodes it once for all of them. Nothing changes
// a frame once it's made.
type frame []byte

// newPayload returns an empty payload with room in front for the header that
// finish writes.
func newPayload(capacity int) []byte {
	return make([]byte, maxHeader, maxHeader+capacity)
}

// finish writes the header in front of the payload that b holds after
// newPayload's room, and returns the frame.
func finish(b []byte, opcode byte) frame {
	length := len(b) - maxHeader
	var start int
	switch {
	case length <= 125:
		start = maxHeader - 2
		b[start+1] = byte(length)
	case length <= 0xFFFF:
		start = maxHeader - 4
		b[start+1] = 126
		binary.BigEndian.PutUint16(b[start+2:], uint16(length))
	default:
		b[start+1] = 127
		binary.BigEndian.PutUint64(b[start+2:], uint64(length))
	}
	b[start] = 0x80 | opcode

	return frame(b[start:])
}

// control returns a frame of opcode carrying payload.
func control(opcode byte, payload []byte) frame {
	return finish(append(newPayload(len(payload)), payload...), opcode)
}

// closing returns a close frame with the status code, or with no code when
// code is zero.
func closing(code uint16) frame {
	if code == 0 {
		return control(opClose, nil)
	}

	return control(opClose, binary.BigEndian.AppendUint16(nil, code))
}

func (f frame) payload() []byte {
	switch f[1] & 0x7F {
	case 126:
		return f[4:]
	case 127:
		return f[10:]
	}

	return f[2:]
}
