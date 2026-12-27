// Package xmodem implements the XMODEM file transfer protocol with support
// for XMODEM-128 (checksum), XMODEM-CRC, and XMODEM-1K variants.
package xmodem

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/taigrr/log-socket/v2/log"
	"github.com/tarm/serial"

	"github.com/taigrr/xmodem/crc16"
)

// XMODEM protocol control bytes.
const (
	SOH = 0x01 // Start of Header (128-byte blocks)
	STX = 0x02 // Start of Text (1024-byte blocks)
	EOT = 0x04 // End of Transmission
	ACK = 0x06 // Acknowledge
	DLE = 0x10 // Data Link Escape
	NAK = 0x15 // Negative Acknowledge
	CAN = 0x18 // Cancel
	SUB = 0x1A // Substitute (default padding byte)
	CRC = 'C'  // CRC mode request
)

// Mode selects the XMODEM variant for a transfer.
const (
	XMode128 Mode = iota // XMODEM-128 with 8-bit checksum
	XModeCRC             // XMODEM-CRC with 16-bit CRC
	XMode1K              // XMODEM-1K with 1024-byte blocks and CRC
)

// crcHandshakeAttempts is the number of 'C' (CRC-request) handshake bytes a
// receiver sends without a valid response before falling back to NAK
// (checksum) mode, per the XMODEM-CRC standard.
const crcHandshakeAttempts = 3

type (
	// Mode represents the XMODEM protocol variant.
	Mode int

	// Port abstracts a serial port for reading, writing, and flushing.
	// *serial.Port satisfies this interface. A Read that returns (0, nil) is
	// treated as a timeout/no-progress condition (as tarm/serial does when its
	// ReadTimeout elapses) and counts against the retry budget.
	Port interface {
		io.ReadWriter
		Flush() error
	}

	// Xmodem manages an XMODEM file transfer over a Port.
	Xmodem struct {
		port    Port
		Padding byte
		Mode    Mode
		retries int
		Timeout time.Duration
	}
)

var (
	// ErrTransferCanceled indicates the transfer was canceled by the remote end
	// or aborted due to too many errors.
	ErrTransferCanceled = errors.New("transfer canceled")

	// ErrSequenceMismatch indicates a received block had an unexpected sequence number.
	ErrSequenceMismatch = errors.New("sequence number mismatch")

	// ErrChecksumMismatch indicates a received block failed checksum or CRC verification.
	ErrChecksumMismatch = errors.New("checksum mismatch")
)

func (x Xmodem) Abort() {
	x.port.Write([]byte{CAN, CAN})
}

func (x Xmodem) writeControl(controlByte byte) error {
	n, err := x.port.Write([]byte{controlByte})
	if err != nil {
		return err
	}
	if n != 1 {
		return io.ErrShortWrite
	}
	return nil
}

// NewWithPort creates an Xmodem instance from an existing serial port.
func NewWithPort(port *serial.Port) *Xmodem {
	return newWithPort(port)
}

// NewWithReadWriter creates an Xmodem instance from any Port implementation.
// This is useful for testing or non-serial transports.
func NewWithReadWriter(port Port) *Xmodem {
	return newWithPort(port)
}

func newWithPort(port Port) *Xmodem {
	return &Xmodem{
		port:    port,
		Padding: SUB,
		Mode:    XModeCRC,
		retries: 10,
		Timeout: time.Second * 5,
	}
}

func New(port string, baud int) (*Xmodem, error) {
	portConfig := &serial.Config{
		Name:        port,
		Baud:        baud,
		ReadTimeout: time.Duration(5) * time.Second,
		Size:        serial.DefaultSize,
		Parity:      serial.ParityNone,
		StopBits:    serial.Stop1,
	}
	p, err := serial.OpenPort(portConfig)
	if err != nil {
		return nil, err
	}
	return &Xmodem{
		port:    p,
		Padding: SUB,
		Mode:    XModeCRC,
		retries: 10,
		Timeout: time.Second * 5,
	}, nil
}

// checksum8 computes a simple 8-bit checksum (sum of all bytes mod 256).
func checksum8(data []byte) byte {
	var sum byte
	for _, b := range data {
		sum += b
	}
	return sum
}

// Send transmits the payload using the XMODEM protocol.
// The receiver initiates the transfer by sending NAK (checksum mode) or
// 'C' (CRC mode). Blocks are retransmitted on NAK up to the configured
// retry limit.
func (x Xmodem) Send(payload bytes.Buffer) error {
	var (
		errorCount = 0
		cancel     = 0
		totalSent  = 0
	)
	if err := x.port.Flush(); err != nil {
		return err
	}
protocolSniff:
	for {
		// Listen for first NAK or CRC
		controlByte, err := x.readByte()
		if err != nil {
			log.Errorf("Error reading from port: %v", err)
			errorCount++
			if errorCount > x.retries {
				log.Errorf("Too many errors, aborting transfer")
				return err
			}
			continue
		}
		switch controlByte {
		case NAK:
			log.Tracef("standard checksum requested (NAK).\n")
			x.Mode = XMode128
			break protocolSniff
		case CRC:
			log.Tracef("16-bit CRC requested (CRC).\n")
			if x.Mode == XMode128 {
				x.Mode = XModeCRC
			}
			break protocolSniff
		case CAN:
			if cancel != 0 {
				log.Errorf("Transmission canceled: received CAN CAN at start-sequence\n")
				return ErrTransferCanceled
			}
			cancel = 1
		case EOT:
			log.Errorf("Transmission canceled: received EOT at start-sequence\n")
			return ErrTransferCanceled
		default:
			log.Debugf("Expected NAK, CRC, CAN, or EOT, got %v", controlByte)
			errorCount++
			if errorCount > x.retries {
				log.Errorf("send error: error_count reached %d, aborting.\n", x.retries)
				return ErrTransferCanceled
			}
		}
	}

	sequence := 1
	packetSize := 128
	if x.Mode == XMode1K {
		packetSize = 1024
	}

	log.Tracef("Sending %d bytes in %d byte blocks", payload.Len(), packetSize)
	for {
		data := make([]byte, packetSize)
		n, err := payload.Read(data)
		if err != nil || n == 0 {
			log.Printf("send: at EOF")
			break
		} else if n < packetSize {
			log.Tracef("send: short read, padding with %d bytes\n", packetSize-n)
			for i := n; i < packetSize; i++ {
				data[i] = x.Padding
			}
		}
		header := make([]byte, 3)
		if x.Mode == XMode1K {
			header[0] = STX
		} else {
			header[0] = SOH
		}
		header[1] = byte(sequence)
		header[2] = byte(255 - sequence)
		var checkSum []byte
		if x.Mode == XMode128 {
			cs := checksum8(data)
			checkSum = []byte{cs}
		} else {
			cs := crc16.CRC(data, 0)
			checkSum = make([]byte, 2)
			checkSum[0] = byte(cs >> 8)
			checkSum[1] = byte(cs & 0xff)
		}
	sendLoop:
		for {
			if totalSent%100 == 0 {
				log.Printf("send: block %d\n", totalSent)
			}
			packet := append(header, data...)
			packet = append(packet, checkSum...)
			written, err := x.port.Write(packet)
			if err == nil && written != len(packet) {
				err = io.ErrShortWrite
			}
			if err != nil {
				log.Errorf("Error writing packet: %v", err)
				errorCount++
				if errorCount > x.retries {
					log.Errorf("send error: error_count reached %d, aborting.\n", x.retries)
					return ErrTransferCanceled
				}
				continue
			}

			// Listen for ACK or NAK
			controlByte, err := x.readByte()
			if err != nil {
				log.Errorf("Error reading from port: %v", err)
				errorCount++
				if errorCount > x.retries {
					log.Errorf("Too many errors, aborting transfer")
					return err
				}
				continue
			}
			switch controlByte {
			case ACK:
				errorCount = 0
				sequence = (sequence + 1) % 256
				totalSent++
				break sendLoop
			case NAK:
				log.Errorf("send error: NAK received for block %d", totalSent)
				errorCount++
				if errorCount > x.retries {
					log.Error("Too many errors, aborting transfer", errorCount)
					return ErrTransferCanceled
				}
			default:
				log.Errorf("send error: expected ACK or NAK, got %v", controlByte)
				errorCount++
				if errorCount > x.retries {
					log.Error("Too many errors, aborting transfer", errorCount)
					return ErrTransferCanceled
				}
			}
		}
	}
	log.Printf("sent final: block %d\n", totalSent)
	for {
		log.Info("sending EOT, awaiting ACK")
		// End of transmission
		if err := x.writeControl(EOT); err != nil {
			log.Errorf("Error writing EOT: %v", err)
			errorCount++
			if errorCount > x.retries {
				log.Errorf("Too many errors, aborting transfer")
				return err
			}
			continue
		}
		log.Info("EOT sent")
		// An ACK should be returned
		controlByte, err := x.readByte()
		if err != nil {
			log.Errorf("Error reading from port: %v", err)
			errorCount++
			if errorCount > x.retries {
				log.Errorf("Too many errors, aborting transfer")
				return err
			}
			continue
		} else {
			log.Tracef("Received `%v`", controlByte)
		}
		switch controlByte {
		case ACK:
			log.Info("ACK received, transmission successful")
			return nil
		default:
			log.Errorf("send error: expected ACK; got %v\n", controlByte)
			errorCount++
			if errorCount > x.retries {
				log.Errorf("EOT was not ACKd, aborting transfer")
				return ErrTransferCanceled
			}
		}
	}
}

func (x Xmodem) readByte() (byte, error) {
	var buf [1]byte
	n, err := x.port.Read(buf[:])
	// io.Reader may return valid data and an error in the same call. The
	// error is dropped here and relies on the reader reporting it again on
	// the next call, as conforming readers do for terminal errors.
	if n == 1 {
		return buf[0], nil
	}
	if n < 0 || n > 1 {
		return 0, io.ErrShortBuffer
	}
	if err != nil {
		return 0, err
	}
	return 0, io.ErrNoProgress
}

// readFull reads exactly len(buf) bytes from the port, retrying partial reads.
func (x Xmodem) readFull(buf []byte) error {
	offset := 0
	for offset < len(buf) {
		n, err := x.port.Read(buf[offset:])
		if n < 0 || n > len(buf)-offset {
			return io.ErrShortBuffer
		}
		offset += n
		// A terminal error does not invalidate a completed read.
		if offset == len(buf) {
			return nil
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
	return nil
}

// receiveBlock reads and validates a single XMODEM block after the header byte.
// Returns the validated data payload, or an error. On recoverable errors it
// returns nil data (caller should NAK and retry).
func (x Xmodem) receiveBlock(header byte, useCRC bool, expectedSeq byte) (data []byte, isDuplicate bool, err error) {
	// Determine block size from header
	var blockSize int
	switch header {
	case SOH:
		blockSize = 128
	case STX:
		blockSize = 1024
	default:
		return nil, false, fmt.Errorf("unexpected header byte 0x%02x", header)
	}

	// Read sequence number and complement.
	seqBuf := make([]byte, 2)
	if err := x.readFull(seqBuf); err != nil {
		return nil, false, fmt.Errorf("reading sequence: %w", err)
	}

	seq := seqBuf[0]
	seqComp := seqBuf[1]

	// Read the data block and checksum/CRC. The entire frame is consumed
	// before any validation so that a rejected block does not leave stray
	// bytes in the stream and desynchronize subsequent reads.
	data = make([]byte, blockSize)
	if err := x.readFull(data); err != nil {
		return nil, false, fmt.Errorf("reading data: %w", err)
	}

	var (
		receivedCRC, computedCRC uint16
		receivedCS, computedCS   byte
	)
	if useCRC {
		crcBuf := make([]byte, 2)
		if err := x.readFull(crcBuf); err != nil {
			return nil, false, fmt.Errorf("reading CRC: %w", err)
		}
		receivedCRC = uint16(crcBuf[0])<<8 | uint16(crcBuf[1])
		computedCRC = crc16.CRC(data, 0)
	} else {
		csBuf := make([]byte, 1)
		if err := x.readFull(csBuf); err != nil {
			return nil, false, fmt.Errorf("reading checksum: %w", err)
		}
		receivedCS = csBuf[0]
		computedCS = checksum8(data)
	}

	// Verify complement now that the full frame has been consumed.
	if seq+seqComp != 255 {
		return nil, false, fmt.Errorf("%w: seq=%d comp=%d", ErrSequenceMismatch, seq, seqComp)
	}

	// Verify checksum/CRC.
	if useCRC {
		if receivedCRC != computedCRC {
			return nil, false, fmt.Errorf("%w: received 0x%04x, computed 0x%04x", ErrChecksumMismatch, receivedCRC, computedCRC)
		}
	} else {
		if receivedCS != computedCS {
			return nil, false, fmt.Errorf("%w: received 0x%02x, computed 0x%02x", ErrChecksumMismatch, receivedCS, computedCS)
		}
	}

	// Check sequence number
	if seq != expectedSeq {
		// Duplicate block (previous sequence) — ACK but don't write
		prevSeq := expectedSeq - 1
		if expectedSeq == 0 {
			prevSeq = 255
		}
		if seq == prevSeq {
			log.Debugf("receive: duplicate block %d, ACK without writing", seq)
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("%w: expected %d, got %d", ErrSequenceMismatch, expectedSeq, seq)
	}

	return data, false, nil
}

// Receive accepts an incoming XMODEM transfer and writes the received data to w.
// The receiver initiates by sending 'C' (for CRC/1K modes) or NAK (for checksum
// mode) to the sender. If the sender does not respond to 'C' after
// crcHandshakeAttempts, the receiver falls back to checksum mode (except for
// XMODEM-1K, which is CRC-only). Blocks are verified and acknowledged until the
// sender signals end of transmission. Per the XMODEM standard the first EOT is
// answered with NAK to guard against a noise-induced EOT; the transfer then
// completes on a confirming EOT (or if the sender, being lenient, does not
// resend EOT), and resumes if real data arrives instead.
//
// Note: the received data may include trailing padding bytes (default SUB/0x1A)
// that the sender used to fill the last block. The caller is responsible for
// stripping padding if the original file size is known.
func (x Xmodem) Receive(w io.Writer) error {
	var (
		errorCount         = 0
		expectedSeq   byte = 1
		totalReceived      = 0
		bytePacket         = make([]byte, 1)
		useCRC             = x.Mode != XMode128
		handshakeDone      = false
	)

	if err := x.port.Flush(); err != nil {
		return err
	}

	// Send initial handshake byte to tell sender we're ready. In CRC/1K mode
	// we send 'C'; if the sender does not respond after crcHandshakeAttempts,
	// fall back to NAK (checksum) mode as required by the XMODEM-CRC standard.
	// XMODEM-1K is CRC-only, so it never falls back.
	crcAttempts := 0
	// noteNoCRCResponse advances the CRC handshake counter and falls back to
	// checksum mode once the sender has failed to give a usable CRC response
	// crcHandshakeAttempts times (whether by silence or garbage). XMODEM-1K is
	// CRC-only and never falls back.
	noteNoCRCResponse := func() {
		if !useCRC || x.Mode == XMode1K {
			return
		}
		crcAttempts++
		if crcAttempts >= crcHandshakeAttempts {
			log.Debugf("receive: no CRC response after %d attempts, falling back to checksum", crcAttempts)
			useCRC = false
			// Give checksum mode a fresh error budget.
			errorCount = 0
		}
	}
	for !handshakeDone && errorCount <= x.retries {
		var initByte byte
		if useCRC {
			initByte = CRC
		} else {
			initByte = NAK
		}
		log.Tracef("receive: sending handshake byte 0x%02x", initByte)
		if err := x.writeControl(initByte); err != nil {
			log.Errorf("Error writing handshake: %v", err)
			errorCount++
			continue
		}

		controlByte, err := x.readByte()
		if err != nil {
			log.Errorf("Timeout waiting for sender: %v", err)
			errorCount++
			noteNoCRCResponse()
			continue
		}

		switch controlByte {
		case SOH, STX, EOT:
			bytePacket[0] = controlByte
			handshakeDone = true
		case CAN:
			log.Errorf("Sender canceled transfer")
			return ErrTransferCanceled
		default:
			log.Debugf("Unexpected byte during handshake: 0x%02x", controlByte)
			errorCount++
			noteNoCRCResponse()
		}
	}
	if !handshakeDone {
		log.Errorf("receive: too many handshake errors, aborting")
		return ErrTransferCanceled
	}

	// Main receive loop
	eotSeen := false
mainLoop:
	for {
		header := bytePacket[0]

		switch header {
		case EOT:
			// Per the XMODEM standard, NAK the first EOT and require a
			// confirming EOT before completing, to guard against a spurious
			// EOT caused by line noise. Stay interoperable with senders that
			// transmit a single EOT: if the sender does not resend EOT the
			// confirmation read times out and the transfer still completes,
			// never failing an otherwise fully-received transfer. If real data
			// (SOH/STX) arrives instead, it is either a resent last block
			// (transfer already complete) or a fresh block (the EOT was
			// spurious and we resume); eotSeen distinguishes the two below.
			log.Debugf("receive: EOT received, sending NAK to confirm")
			if err := x.writeControl(NAK); err != nil {
				return err
			}
			for attempt := 0; attempt <= x.retries; attempt++ {
				controlByte, err := x.readByte()
				if err != nil {
					// No response to our NAK: accept the single EOT.
					break
				}
				if controlByte == EOT {
					break
				}
				if controlByte == CAN {
					// A cancel during confirmation must not be swallowed.
					bytePacket[0] = CAN
					continue mainLoop
				}
				if controlByte == SOH || controlByte == STX {
					log.Debugf("receive: data after EOT, evaluating block")
					eotSeen = true
					bytePacket[0] = controlByte
					continue mainLoop
				}
				// Ignore anything else and keep waiting for confirmation.
			}
			log.Info("receive: EOT acknowledged, transfer complete")
			if err := x.writeControl(ACK); err != nil {
				return err
			}
			log.Printf("receive: transfer complete, %d blocks received", totalReceived)
			return nil
		case CAN:
			controlByte, err := x.readByte()
			if err == nil && controlByte == CAN {
				log.Errorf("receive: double CAN, transfer canceled")
				return ErrTransferCanceled
			}
			log.Debugf("receive: single CAN, treating as error")
			errorCount++
			if errorCount > x.retries {
				return ErrTransferCanceled
			}
			if err == nil {
				// Not a second CAN: process the byte we already read as the
				// next header rather than discarding it (avoids desync).
				bytePacket[0] = controlByte
				continue mainLoop
			}
			if err := x.writeControl(NAK); err != nil {
				return err
			}
		case SOH, STX:
			// afterEOT is consumed as a one-shot: only the block immediately
			// following an EOT-NAK is treated as a possible end-of-transfer
			// resend, so a stale flag cannot later short-circuit the transfer.
			afterEOT := eotSeen
			eotSeen = false
			data, isDuplicate, err := x.receiveBlock(header, useCRC, expectedSeq)
			if err != nil {
				log.Errorf("receive: block error: %v", err)
				errorCount++
				if errorCount > x.retries {
					x.Abort()
					return err
				}
				if err := x.writeControl(NAK); err != nil {
					return err
				}
			} else if isDuplicate {
				if afterEOT {
					// The sender resent the last block in response to our
					// EOT-NAK: the transfer is already fully received. ACK the
					// block and complete rather than failing it.
					log.Info("receive: duplicate after EOT, transfer complete")
					if err := x.writeControl(ACK); err != nil {
						return err
					}
					log.Printf("receive: transfer complete, %d blocks received", totalReceived)
					return nil
				}
				// ACK the duplicate (the sender missed our previous ACK), but
				// count it against the retry ceiling so a sender stuck resending
				// an already-received block cannot loop forever. A fresh block
				// resets the count.
				errorCount++
				if errorCount > x.retries {
					x.Abort()
					return ErrTransferCanceled
				}
				if err := x.writeControl(ACK); err != nil {
					return err
				}
			} else {
				written, err := w.Write(data)
				if err == nil && written != len(data) {
					err = io.ErrShortWrite
				}
				if err != nil {
					log.Errorf("Error writing received data: %v", err)
					x.Abort()
					return err
				}
				errorCount = 0
				expectedSeq = byte((int(expectedSeq) + 1) % 256)
				totalReceived++
				log.Tracef("receive: block %d ACK'd", totalReceived)
				if err := x.writeControl(ACK); err != nil {
					return err
				}
			}
		default:
			log.Errorf("receive: unexpected header byte 0x%02x", header)
			errorCount++
			if errorCount > x.retries {
				x.Abort()
				return ErrTransferCanceled
			}
			if err := x.writeControl(NAK); err != nil {
				return err
			}
		}

		// Read next header byte, retrying on transient read failures so a
		// failed read never re-drives the state machine with a stale header.
		for {
			controlByte, err := x.readByte()
			if err != nil {
				log.Errorf("Error reading next header: %v", err)
				errorCount++
				if errorCount > x.retries {
					x.Abort()
					return err
				}
				if err := x.writeControl(NAK); err != nil {
					return err
				}
				continue
			}
			bytePacket[0] = controlByte
			break
		}
	}
}
