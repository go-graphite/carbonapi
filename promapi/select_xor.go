package promapi

import (
	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
)

// Only the current compressed chunk is open. The same iterator and chunk
// header can be reused by the evaluator across series and windows.
type xorIterator struct {
	data  []byte
	chunk chunkenc.XORChunk
	iter  chunkenc.Iterator
	valid bool
	start bool
	err   error
}

func (it *xorIterator) reset(data []byte) {
	it.data, it.valid, it.start, it.err = data, false, true, nil
}

func (it *xorIterator) Next() chunkenc.ValueType {
	for it.err == nil {
		if !it.start {
			if vt := it.iter.Next(); vt != chunkenc.ValNone {
				it.valid = true
				return vt
			}
			if it.err = it.iter.Err(); it.err != nil {
				break
			}
		}
		if len(it.data) == 0 {
			break
		}
		chunk, rest, err := promwire.XORChunk(it.data)
		if err != nil {
			it.err = err
			break
		}
		it.data = rest
		it.chunk.Reset(chunk)
		it.iter = it.chunk.Iterator(it.iter)
		it.start = false
	}
	it.valid = false
	return chunkenc.ValNone
}

// A timestamp alias distinguishes chunkenc.Iterator.Seek from io.Seeker for vet.
type chunkTimestamp = int64

func (it *xorIterator) Seek(t chunkTimestamp) chunkenc.ValueType {
	if it.valid && it.AtT() >= t {
		return chunkenc.ValFloat
	}
	for it.Next() != chunkenc.ValNone {
		if it.AtT() >= t {
			return chunkenc.ValFloat
		}
	}
	return chunkenc.ValNone
}

func (it *xorIterator) At() (int64, float64) { return it.iter.At() }
func (it *xorIterator) AtT() int64           { return it.iter.AtT() }
func (*xorIterator) AtST() int64             { return 0 }
func (it *xorIterator) AtHistogram(*histogram.Histogram) (int64, *histogram.Histogram) {
	return it.AtT(), nil
}
func (it *xorIterator) AtFloatHistogram(*histogram.FloatHistogram) (int64, *histogram.FloatHistogram) {
	return it.AtT(), nil
}
func (it *xorIterator) Err() error { return it.err }
