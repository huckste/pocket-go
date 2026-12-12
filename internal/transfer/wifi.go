package transfer

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Rejections callers can match with errors.Is.
var (
	ErrInvalidSize = errors.New("transfer: invalid size")
	ErrFraming     = errors.New("transfer: invalid framing")
	ErrSequence    = errors.New("transfer: sequence mismatch")
	ErrChecksum    = errors.New("transfer: checksum mismatch")
)

// ReadV12 streams a verified MP3 payload out of the firmware V12 TCP
// framing, writing exactly size payload bytes to dst.
//
// Each big-endian frame is [length:2][sequence:2][payload:length-2][sum:3].
// This stops after the final checksum; the caller verifies BLE OFF and commits dst.
func ReadV12(dst io.Writer, src io.Reader, size int64) error {
	if dst == nil || src == nil {
		return errors.New("transfer: nil writer or reader")
	}
	if size <= 0 {
		return fmt.Errorf("%w: %d", ErrInvalidSize, size)
	}

	var buf [3]byte
	var data [65533]byte
	remaining := size
	seq := uint16(1)
	for remaining > 0 {
		if _, err := io.ReadFull(src, buf[:2]); err != nil {
			return fmt.Errorf("%w: frame length: %w", ErrFraming, err)
		}
		length := binary.BigEndian.Uint16(buf[:2])
		payloadLen := int(length) - 2 // length includes the 2-byte sequence
		if payloadLen <= 0 {
			return fmt.Errorf("%w: length %d leaves no payload", ErrFraming, length)
		}
		if int64(payloadLen) > remaining {
			return fmt.Errorf("%w: %d-byte payload exceeds %d bytes announced", ErrFraming, payloadLen, remaining)
		}
		if _, err := io.ReadFull(src, buf[:2]); err != nil {
			return fmt.Errorf("%w: frame sequence: %w", ErrFraming, err)
		}
		if got := binary.BigEndian.Uint16(buf[:2]); got != seq {
			return fmt.Errorf("%w: got %d, want %d", ErrSequence, got, seq)
		}
		payload := data[:payloadLen]
		if _, err := io.ReadFull(src, payload); err != nil {
			return fmt.Errorf("%w: frame payload: %w", ErrFraming, err)
		}
		var sum uint32
		for _, b := range payload {
			sum += uint32(b)
		}
		if _, err := io.ReadFull(src, buf[:3]); err != nil {
			return fmt.Errorf("%w: frame checksum: %w", ErrFraming, err)
		}
		if got := uint32(buf[0])<<16 | uint32(buf[1])<<8 | uint32(buf[2]); got != sum {
			return fmt.Errorf("%w: got %06x, want %06x", ErrChecksum, got, sum)
		}
		if err := writeFull(dst, payload); err != nil {
			return err
		}
		remaining -= int64(payloadLen)
		seq++ // uint16 modulo wrap; not yet observed on the wire
	}
	return nil
}

func writeFull(dst io.Writer, payload []byte) error {
	written, err := dst.Write(payload)
	if err == nil && written != len(payload) {
		return io.ErrShortWrite
	}
	return err
}
