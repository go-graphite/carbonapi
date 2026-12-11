package promql

import (
	"math/bits"
	"testing"
)

func TestStrictLargePointPoolBound(t *testing.T) {
	ev := evaluator{strictCompatibility: true}
	for i, pool := range largeStrictFPointPools {
		pointCapacity := 1 << (i + len(strictFPointPools))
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
	oversizedCapacity := maxPointsSliceSize + 1
	class := bits.Len(uint(maxPointsSliceSize)) - 1
	last := largeStrictFPointPools[class-len(strictFPointPools)]
	before := len(last)
	putFPointSlice(make([]FPoint, 1, oversizedCapacity), true)
	if len(last) != before {
		t.Fatal("strict pool retained an oversized slice")
	}
}
