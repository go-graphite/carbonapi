// Package remote writes the Prometheus streamed remote-read frame envelope.
package remote

import (
	"encoding/binary"
	"hash/crc32"
	"io"
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// WriteFrame writes a varint length, big-endian CRC32C and protobuf payload.
func WriteFrame(w io.Writer, payload []byte) error {
	var header [binary.MaxVarintLen64 + 4]byte
	n := binary.PutUvarint(header[:], uint64(len(payload)))
	binary.BigEndian.PutUint32(header[n:], crc32.Checksum(payload, castagnoli))
	if written, err := w.Write(header[:n+4]); err != nil {
		return err
	} else if written != n+4 {
		return io.ErrShortWrite
	}
	if written, err := w.Write(payload); err != nil {
		return err
	} else if written != len(payload) {
		return io.ErrShortWrite
	}
	return nil
}
