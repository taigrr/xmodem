package crc16

import "testing"

func TestCRCString(t *testing.T) {
	crc := CRCString("helloworld", 0)
	if crc != 0x4ab3 {
		t.Errorf("CRCString(\"helloworld\") = %x, want 0x4ab3", crc)
	}
	crc = CRCString("123456789", 0)
	if crc != 0x31c3 {
		t.Errorf("CRCString(\"123456789\") = %x, want 0x31c3", crc)
	}
}

func TestCRC(t *testing.T) {
	crc := CRC([]byte{0x00, 0x01, 0x02, 0x03, 0x04}, 0)
	if crc != 0x0d03 {
		t.Errorf("CRC(01234) = 0x%x, want 0x0d03", crc)
	}
}

// bitwiseCRC is a table-independent CRC-16/XMODEM reference.
func bitwiseCRC(data []byte, seed uint16) uint16 {
	const polynomial uint16 = 0x1021
	checksum := seed
	for _, value := range data {
		checksum ^= uint16(value) << 8
		for bit := 0; bit < 8; bit++ {
			if checksum&0x8000 != 0 {
				checksum = checksum<<1 ^ polynomial
			} else {
				checksum <<= 1
			}
		}
	}
	return checksum
}

func TestCRCBinaryAndSeeds(t *testing.T) {
	// Exercise every lookup-table entry, including the high-bit byte values
	// absent from the printable-string vectors.
	for _, seed := range []uint16{0, 1, 0x8000, 0xffff, 0x1234} {
		for value := 0; value <= 0xff; value++ {
			data := []byte{byte(value)}
			want := bitwiseCRC(data, seed)
			if got := CRC(data, seed); got != want {
				t.Fatalf("CRC(%x, %04x) = %04x, want %04x", data, seed, got, want)
			}
			if got := CRCString(string(data), seed); got != want {
				t.Fatalf("CRCString(%x, %04x) = %04x, want %04x", data, seed, got, want)
			}
		}
	}
}

func TestCRCStreaming(t *testing.T) {
	data := make([]byte, 1024)
	for index := range data {
		data[index] = byte(index)
	}
	for _, seed := range []uint16{0, 0xffff} {
		want := bitwiseCRC(data, seed)
		for split := 0; split <= len(data); split++ {
			partial := CRC(data[:split], seed)
			if got := CRC(data[split:], partial); got != want {
				t.Fatalf("split %d, seed %04x: got %04x, want %04x", split, seed, got, want)
			}
		}
		if got := CRC(nil, seed); got != seed {
			t.Errorf("CRC(nil, %04x) = %04x, want unchanged seed", seed, got)
		}
		if got := CRCString("", seed); got != seed {
			t.Errorf("CRCString(empty, %04x) = %04x, want unchanged seed", seed, got)
		}
	}
}

func TestCRCResidue(t *testing.T) {
	data := []byte{0x00, 0x80, 0xff, 0x01, 0x7f}
	checksum := CRC(data, 0)
	// XMODEM sends the checksum most-significant byte first. A complete
	// payload plus its checksum must have zero residue.
	frame := append(append([]byte(nil), data...), byte(checksum>>8), byte(checksum))
	if got := CRC(frame, 0); got != 0 {
		t.Fatalf("CRC(payload + checksum) = %04x, want zero residue", got)
	}
	for bit := 0; bit < len(frame)*8; bit++ {
		corrupted := append([]byte(nil), frame...)
		corrupted[bit/8] ^= 1 << (bit % 8)
		if CRC(corrupted, 0) == 0 {
			t.Errorf("single-bit corruption at bit %d went undetected", bit)
		}
	}
}
