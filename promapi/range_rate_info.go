package promapi

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"math"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
)

const (
	selectRangePublicKeyHeader = "X-Prom-Select-Range-Public-Key"
	selectRangeRateInfoHeader  = "X-Prom-Select-Range-Rate-Info"
	selectRangeSignatureHeader = "X-Prom-Select-Range-Signature"
	maxRangeInfoBytes          = 8192
)

var errInvalidRangeRateInfo = errors.New("invalid signed Select range rate info")

func possibleNonCounter(name string) bool {
	return name != "" && !strings.HasSuffix(name, "_total") && !strings.HasSuffix(name, "_sum") &&
		!strings.HasSuffix(name, "_count") && !strings.HasSuffix(name, "_bucket")
}

func (b backend) rangeRateInfoKey(fn string, matchers []*labels.Matcher) *[ed25519.PublicKeySize]byte {
	if fn != "rate" && fn != "increase" || b.rangeKey == nil || b.selectCapabilities()&selectRangeRateInfo == 0 {
		return nil
	}
	var named bool
	for _, matcher := range matchers {
		if matcher.Name != labels.MetricName {
			continue
		}
		if matcher.Type == labels.MatchEqual && !possibleNonCounter(matcher.Value) {
			return nil
		}
		named = named || matcher.Type == labels.MatchEqual || matcher.Type == labels.MatchRegexp
	}
	if named {
		return b.rangeKey.Load()
	}
	return nil
}

// The signed format mirrors the backend's canonical range digest. The hint
// binds the names to the request, source counts and exact decoded rows.
type signedRangeRateInfo struct {
	hash      hash.Hash
	grouped   bool
	names     []string
	signature []byte
	buf       [16]byte
}

func readSignedRangeRateInfo(header http.Header, req promwire.SelectRequest, series, samples int) (*signedRangeRateInfo, error) {
	signatures := header.Values(selectRangeSignatureHeader)
	names := header.Values(selectRangeRateInfoHeader)
	if len(signatures) != 1 || len(signatures[0]) != hex.EncodedLen(ed25519.SignatureSize) ||
		len(names) > series || series > 4<<20 || samples < series {
		return nil, errInvalidRangeRateInfo
	}
	signature, err := hex.DecodeString(signatures[0])
	if err != nil {
		return nil, errInvalidRangeRateInfo
	}
	digest := newRangeRateInfoDigest(promwire.EncodeSelectRequest(req), req.Aggregate.Op != promwire.AggregateNone, series, samples, len(names))
	digest.signature = signature
	var size int
	for _, field := range names {
		size += len(selectRangeRateInfoHeader) + 4 + len(field)
		if size > maxRangeInfoBytes {
			return nil, errInvalidRangeRateInfo
		}
		raw, err := base64.RawURLEncoding.Strict().DecodeString(field)
		name := string(raw)
		if err != nil || !utf8.ValidString(name) || !possibleNonCounter(name) ||
			len(digest.names) > 0 && digest.names[len(digest.names)-1] >= name {
			return nil, errInvalidRangeRateInfo
		}
		digest.names = append(digest.names, name)
		digest.writeString(name)
	}
	return digest, nil
}

func newRangeRateInfoDigest(request []byte, grouped bool, series, samples, names int) *signedRangeRateInfo {
	d := &signedRangeRateInfo{hash: sha256.New(), grouped: grouped}
	if d.grouped {
		d.hash.Write([]byte("carbon-select-range-groups-v1"))
	} else {
		d.hash.Write([]byte("carbon-select-range-v1"))
	}
	d.writeInt(int64(len(request)))
	d.hash.Write(request)
	d.writeInt(int64(series))
	d.writeInt(int64(samples))
	d.writeInt(int64(names))
	return d
}

func (d *signedRangeRateInfo) writeInt(value int64) {
	binary.LittleEndian.PutUint64(d.buf[:8], uint64(value))
	d.hash.Write(d.buf[:8])
}

func (d *signedRangeRateInfo) writeString(value string) {
	d.writeInt(int64(len(value)))
	d.hash.Write([]byte(value))
}

func (d *signedRangeRateInfo) addRow(ctx context.Context, row *rangeResultSeries, it chunkenc.Iterator) (chunkenc.Iterator, error) {
	if d.grouped {
		d.writeInt(int64(len(row.order)))
		for _, entry := range row.order {
			d.writeInt(int64(entry))
		}
	}
	d.writeInt(int64(row.labels.Len()))
	row.labels.Range(func(label labels.Label) {
		d.writeString(label.Name)
		d.writeString(label.Value)
	})
	d.writeInt(int64(row.points))
	it = row.Iterator(it)
	for typ := it.Next(); typ != chunkenc.ValNone; typ = it.Next() {
		if typ != chunkenc.ValFloat {
			return it, errInvalidRangeRateInfo
		}
		t, value := it.At()
		binary.LittleEndian.PutUint64(d.buf[:8], uint64(t))
		binary.LittleEndian.PutUint64(d.buf[8:], math.Float64bits(value))
		d.hash.Write(d.buf[:])
	}
	if it.Err() != nil {
		return it, errInvalidRangeRateInfo
	}
	return it, ctx.Err()
}
