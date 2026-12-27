package xmodem

import (
	"bytes"
	"testing"
)

// Exercise the receive state machine across 255 -> 0 -> 1, including lost
// ACKs on both sides of the wrap. Retransmissions must not duplicate output.
func TestReceiveSequenceWrapWithDuplicates(t *testing.T) {
	for _, test := range []struct {
		name      string
		mode      Mode
		header    byte
		blockSize int
		handshake byte
	}{
		{"checksum", XMode128, SOH, 128, NAK},
		{"crc", XModeCRC, SOH, 128, CRC},
		{"1k", XMode1K, STX, 1024, CRC},
	} {
		t.Run(test.name, func(t *testing.T) {
			port := newMockPort()
			var want bytes.Buffer
			controls := []byte{test.handshake}
			for block := 1; block <= 257; block++ {
				data := make([]byte, test.blockSize)
				for index := range data {
					data[index] = byte(block + index)
				}
				// Distinguish block 257 from block 1 despite the repeated sequence.
				data[0] = byte(block >> 8)
				want.Write(data)
				frame := buildBlock(test.header, byte(block), data, test.mode != XMode128)
				port.readBuf.Write(frame)
				controls = append(controls, ACK)
				if block == 255 || block == 256 {
					port.readBuf.Write(frame)
					controls = append(controls, ACK)
				}
			}
			port.readBuf.Write([]byte{EOT, EOT})
			controls = append(controls, NAK, ACK)
			modem := NewWithReadWriter(port)
			modem.Mode = test.mode
			var got bytes.Buffer
			if err := modem.Receive(&got); err != nil {
				t.Fatalf("Receive: %v", err)
			}
			if !bytes.Equal(got.Bytes(), want.Bytes()) {
				t.Fatalf("received payload differs: got %d bytes, want %d", got.Len(), want.Len())
			}
			if !bytes.Equal(port.writeBuf.Bytes(), controls) {
				t.Fatalf("control stream = %v, want %v", port.writeBuf.Bytes(), controls)
			}
			if port.readBuf.Len() != 0 {
				t.Fatalf("left %d unread wire bytes", port.readBuf.Len())
			}
		})
	}
}
