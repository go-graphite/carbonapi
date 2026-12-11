package promql

import (
	"math/bits"
	"testing"
	"unsafe"
)

func TestStrictLargePointPoolBound(t *testing.T) {
	ev := evaluator{strictCompatibility: true}
	retainedBytes := 0
	for i, pool := range largeStrictFPointPools {
		class := i + len(strictFPointPools)
		pointCapacity := min(maxPointsSliceSize, 1<<(class+1)-1)
		// Isolate each size class without relying on process-wide GC.
		for len(pool) > 0 {
			<-pool
		}
		t.Cleanup(func() {
			for len(pool) > 0 {
				<-pool
			}
		})
		for j := 0; j < retainedFPointSlices+2; j++ {
			putFPointSlice(make([]FPoint, 1, pointCapacity), true)
		}
		if got := len(pool); got != retainedFPointSlices {
			t.Fatalf("capacity %d retained %d slices, want %d", pointCapacity, got, retainedFPointSlices)
		}
		retainedBytes += len(pool) * pointCapacity * int(unsafe.Sizeof(FPoint{}))
		first := ev.getFPointSlice(pointCapacity)
		second := ev.getFPointSlice(pointCapacity)
		if len(first) != 0 || len(second) != 0 || cap(first) < pointCapacity || cap(second) < pointCapacity {
			t.Fatalf("capacity %d returned unusable leases", pointCapacity)
		}
		first = append(first, FPoint{F: 1})
		second = append(second, FPoint{F: 2})
		if first[0].F != 1 || second[0].F != 2 {
			t.Fatalf("capacity %d returned overlapping leases", pointCapacity)
		}
	}
	// Each size class above was saturated with slices of its maximum capacity.
	const wantRetainedBytes = 12_980_224
	if retainedBytes != wantRetainedBytes {
		t.Fatalf("large strict pools retain %d bytes, want %d", retainedBytes, wantRetainedBytes)
	}
	oversizedCapacity := maxPointsSliceSize + 1
	class := bits.Len(uint(maxPointsSliceSize)) - 1
	last := largeStrictFPointPools[class-len(strictFPointPools)]
	before := len(last)
	putFPointSlice(make([]FPoint, 1, oversizedCapacity), true)
	if len(last) != before {
		t.Fatal("strict pool retained an oversized slice")
	}
}
