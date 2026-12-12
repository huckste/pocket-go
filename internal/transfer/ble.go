package transfer

import (
	"bytes"
	"errors"
	"fmt"
	"io"
)

var (
	ErrOverflow = errors.New("transfer: overflow")
	ErrFinished = errors.New("transfer: finished")
)

const blockSize = 4096

// BLE assembles one streaming BLE audio download into dst.
// The caller checks MCU&OFF before publishing dst and feeds packets in order.
type BLE struct {
	dst        io.Writer
	size       int64
	maxPayload int
	written    int64
	raw        int64
	removed    int64
	last       []byte
	finished   bool
}

// NewBLE uses the negotiated notification payload limit (ATT MTU minus 3).
func NewBLE(dst io.Writer, size int64, maxPayload int) (*BLE, error) {
	if dst == nil {
		return nil, errors.New("transfer: nil writer")
	}
	if size <= 0 {
		return nil, fmt.Errorf("%w: %d", ErrInvalidSize, size)
	}
	if maxPayload <= 0 {
		return nil, fmt.Errorf("%w: max payload %d", ErrInvalidSize, maxPayload)
	}
	return &BLE{dst: dst, size: size, maxPayload: maxPayload}, nil
}

// WritePacket accepts one audio notification, in order. Retained bytes are
// written to dst immediately; only verified duplicate copies are dropped.
func (b *BLE) WritePacket(packet []byte) error {
	if b.finished {
		return ErrFinished
	}
	if len(packet) == 0 {
		return fmt.Errorf("%w: empty notification", ErrFraming)
	}
	if len(packet) > b.maxPayload {
		return fmt.Errorf("%w: %d bytes exceeds the negotiated max %d", ErrFraming, len(packet), b.maxPayload)
	}

	// The recorder repeats short block and file tails. Equal full packets are audio.
	if b.last != nil && bytes.Equal(packet, b.last) &&
		len(packet) < b.maxPayload &&
		(b.written == b.size || b.written%blockSize == 0) {
		b.raw += int64(len(packet))
		b.removed += int64(len(packet))
		b.last = nil // only one immediate copy is ever dropped
		return nil
	}

	if int64(len(packet)) > b.size-b.written {
		return fmt.Errorf("%w: packet of %d bytes exceeds the %d remaining", ErrOverflow, len(packet), b.size-b.written)
	}
	if err := writeFull(b.dst, packet); err != nil {
		return err
	}
	b.raw += int64(len(packet))
	b.written += int64(len(packet))
	// Copy: the notification slice belongs to the caller and the transport.
	b.last = append(b.last[:0], packet...)
	return nil
}

// Finish checks that the retained count equals the announced file size.
func (b *BLE) Finish() error {
	if b.finished {
		return ErrFinished
	}
	b.finished = true
	if b.written != b.size {
		return fmt.Errorf("transfer: %d retained bytes, %d announced", b.written, b.size)
	}
	return nil
}

// Counts reports Raw = Removed + Retained for packets accepted by WritePacket.
type Counts struct {
	Raw      int64
	Removed  int64
	Retained int64
}

// Counts returns the current accounting.
func (b *BLE) Counts() Counts {
	return Counts{Raw: b.raw, Removed: b.removed, Retained: b.written}
}
