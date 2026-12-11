package promwire

import (
	"encoding/binary"
	"errors"
)

// XORChunk consumes one length-delimited Prometheus XOR chunk. The frame
// header provides count accounting without decoding timestamps or values.
func XORChunk(data []byte) (chunk, rest []byte, err error) {
	n, size := binary.Uvarint(data)
	if size <= 0 || n < 11 || n > uint64(len(data)-size) {
		return nil, nil, errors.New("invalid select XOR chunk frame")
	}
	end := size + int(n)
	return data[size:end], data[end:], nil
}

// XORSampleCount counts samples in a length-prefixed XOR chunk stream.
func XORSampleCount(data []byte) (count int, err error) {
	for len(data) != 0 {
		chunk, rest, err := XORChunk(data)
		if err != nil {
			return 0, err
		}
		n := binary.BigEndian.Uint16(chunk)
		if n == 0 {
			return 0, errors.New("empty select XOR chunk")
		}
		count += int(n)
		data = rest
	}
	return count, nil
}
