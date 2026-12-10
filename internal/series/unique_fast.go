package series

import (
	"bytes"
	"encoding/binary"
	"runtime"
	"sync"

	"github.com/msjurset/golars/internal/array"
	"github.com/msjurset/golars/internal/dtype"
)

const (
	uHashSeed = uint64(0x9E3779B97F4A7C15)
	uHashM1   = uint64(0xBF58476D1CE4E5B9)
)

func hashBytesSeries(b []byte) uint64 {
	n := len(b)
	h := uHashSeed ^ uint64(n)*uHashM1
	switch {
	case n == 0:
		return h
	case n <= 3:
		v := uint64(b[0]) | uint64(b[n>>1])<<8 | uint64(b[n-1])<<16
		h ^= v
		h *= uHashM1
		return h ^ (h >> 29)
	case n <= 8:
		lo := uint64(binary.LittleEndian.Uint32(b[:4]))
		hi := uint64(binary.LittleEndian.Uint32(b[n-4:]))
		h ^= lo | (hi << 32)
		h *= uHashM1
		return h ^ (h >> 29)
	default:
		i := 0
		for ; i+8 <= n; i += 8 {
			w := binary.LittleEndian.Uint64(b[i:])
			h ^= w
			h *= uHashM1
			h ^= h >> 27
		}
		if i < n {
			w := binary.LittleEndian.Uint64(b[n-8:])
			h ^= w
			h *= uHashM1
		}
		return h ^ (h >> 29)
	}
}

// uniqueInt64Parallel performs order-preserving unique on a non-null int64
// slice using 64-way parallel hash partitioning so each partition's hash table
// stays L2-cache resident.
func isSortedInt64Asc(vals []int64) bool {
	for i := 1; i < len(vals); i++ {
		if vals[i] < vals[i-1] {
			return false
		}
	}
	return true
}

func isSortedInt64Desc(vals []int64) bool {
	for i := 1; i < len(vals); i++ {
		if vals[i] > vals[i-1] {
			return false
		}
	}
	return true
}

func uniqueSortedInt64(name string, vals []int64) *Series {
	n := len(vals)
	// Fast check: strictly monotonic (no duplicates at all).
	strict := true
	for i := 1; i < n; i++ {
		if vals[i] == vals[i-1] {
			strict = false
			break
		}
	}
	if strict {
		out := make([]int64, n)
		copy(out, vals)
		return New(name, array.NewTypedArray(out, dtype.Int64, nil))
	}
	out := make([]int64, 0, n/2)
	out = append(out, vals[0])
	prev := vals[0]
	for i := 1; i < n; i++ {
		if vals[i] != prev {
			out = append(out, vals[i])
			prev = vals[i]
		}
	}
	return New(name, array.NewTypedArray(out, dtype.Int64, nil))
}

func uniqueInt64Parallel(name string, vals []int64) *Series {
	n := len(vals)

	// Fast O(n) check for sorted ascending/descending data (fails immediately on
	// unsorted inputs).
	if isSortedInt64Asc(vals) || isSortedInt64Desc(vals) {
		return uniqueSortedInt64(name, vals)
	}

	nWorkers := runtime.GOMAXPROCS(0)
	if nWorkers < 2 {
		nWorkers = 2
	}

	const numParts = 64
	const partShift = 58 // top 6 bits of 64-bit hash

	chunkSize := (n + nWorkers - 1) / nWorkers
	counts := make([][numParts]int, nWorkers)

	// Pass 1: parallel count per partition.
	var wg sync.WaitGroup
	for w := 0; w < nWorkers; w++ {
		start := w * chunkSize
		end := start + chunkSize
		if end > n {
			end = n
		}
		if start >= end {
			break
		}
		wg.Add(1)
		go func(wid, s, e int) {
			defer wg.Done()
			var c [numParts]int
			for i := s; i < e; i++ {
				p := (uint64(vals[i]) * uHashSeed) >> partShift
				c[p]++
			}
			counts[wid] = c
		}(w, start, end)
	}
	wg.Wait()

	// Prefix sums: compute global partition boundaries and per-worker write offsets.
	var partStart [numParts + 1]int
	workerOff := make([][numParts]int, nWorkers)
	cur := 0
	for p := 0; p < numParts; p++ {
		partStart[p] = cur
		for w := 0; w < nWorkers; w++ {
			workerOff[w][p] = cur
			cur += counts[w][p]
		}
	}
	partStart[numParts] = cur

	// Pass 2: parallel scatter into partition buffers (preserving ascending index order per partition).
	partVals := make([]int64, n)
	partIdx := make([]int32, n)
	for w := 0; w < nWorkers; w++ {
		start := w * chunkSize
		end := start + chunkSize
		if end > n {
			end = n
		}
		if start >= end {
			break
		}
		wg.Add(1)
		go func(wid, s, e int) {
			defer wg.Done()
			off := workerOff[wid]
			for i := s; i < e; i++ {
				v := vals[i]
				p := (uint64(v) * uHashSeed) >> partShift
				dst := off[p]
				partVals[dst] = v
				partIdx[dst] = int32(i)
				off[p] = dst + 1
			}
		}(w, start, end)
	}
	wg.Wait()

	// Pass 3: parallel deduplication within each partition (L2-resident hash table).
	keep := make([]byte, n)
	partUnique := make([]int, numParts)
	partsPerWorker := (numParts + nWorkers - 1) / nWorkers

	for w := 0; w < nWorkers; w++ {
		pStart := w * partsPerWorker
		pEnd := pStart + partsPerWorker
		if pEnd > numParts {
			pEnd = numParts
		}
		if pStart >= pEnd {
			break
		}
		wg.Add(1)
		go func(ps, pe int) {
			defer wg.Done()
			// Reuse hash table buffers across partitions assigned to this worker.
			var htVals []int64
			var htOcc []byte
			for p := ps; p < pe; p++ {
				lo, hi := partStart[p], partStart[p+1]
				pLen := hi - lo
				if pLen == 0 {
					continue
				}
				htCap := nextPow2(pLen * 2)
				if cap(htVals) < htCap {
					htVals = make([]int64, htCap)
					htOcc = make([]byte, htCap)
				} else {
					htVals = htVals[:htCap]
					htOcc = htOcc[:htCap]
					clear(htOcc)
				}
				hmask := uint64(htCap - 1)
				uniq := 0
				for k := lo; k < hi; k++ {
					v := partVals[k]
					pos := (uint64(v) * uHashSeed) & hmask
					for {
						if htOcc[pos] == 0 {
							htOcc[pos] = 1
							htVals[pos] = v
							keep[partIdx[k]] = 1
							uniq++
							break
						}
						if htVals[pos] == v {
							break
						}
						pos = (pos + 1) & hmask
					}
				}
				partUnique[p] = uniq
			}
		}(pStart, pEnd)
	}
	wg.Wait()

	totalUnique := 0
	for _, u := range partUnique {
		totalUnique += u
	}

	// Fast path: all elements are unique.
	if totalUnique == n {
		out := make([]int64, n)
		copy(out, vals)
		return New(name, array.NewTypedArray(out, dtype.Int64, nil))
	}

	// Pass 4: parallel compaction in original order.
	chunkCounts := make([]int, nWorkers)
	for w := 0; w < nWorkers; w++ {
		start := w * chunkSize
		end := start + chunkSize
		if end > n {
			end = n
		}
		if start >= end {
			break
		}
		wg.Add(1)
		go func(wid, s, e int) {
			defer wg.Done()
			c := 0
			for i := s; i < e; i++ {
				c += int(keep[i])
			}
			chunkCounts[wid] = c
		}(w, start, end)
	}
	wg.Wait()

	chunkOffsets := make([]int, nWorkers)
	off := 0
	for w := 0; w < nWorkers; w++ {
		chunkOffsets[w] = off
		off += chunkCounts[w]
	}

	out := make([]int64, totalUnique)
	for w := 0; w < nWorkers; w++ {
		start := w * chunkSize
		end := start + chunkSize
		if end > n {
			end = n
		}
		if start >= end || chunkCounts[w] == 0 {
			continue
		}
		wg.Add(1)
		go func(wid, s, e, dstStart int) {
			defer wg.Done()
			dst := dstStart
			for i := s; i < e; i++ {
				if keep[i] != 0 {
					out[dst] = vals[i]
					dst++
				}
			}
		}(w, start, end, chunkOffsets[w])
	}
	wg.Wait()

	return New(name, array.NewTypedArray(out, dtype.Int64, nil))
}

// ---------------------------------------------------------------------------
// Fast parallel String Unique and NUnique (zero Go string allocations)
// ---------------------------------------------------------------------------

type strSetSlot struct {
	hash     uint64
	firstRow int32 // 1-based (0 = empty)
}

type strLocalSet struct {
	slots     []strSetSlot
	mask      uint64
	firstRows []int32
	firstHash []uint64
}

func newStrLocalSet(initCap int) strLocalSet {
	size := uint64(64)
	for size < uint64(initCap)*2 {
		size <<= 1
	}
	return strLocalSet{
		slots:     make([]strSetSlot, size),
		mask:      size - 1,
		firstRows: make([]int32, 0, 32),
		firstHash: make([]uint64, 0, 32),
	}
}

func (st *strLocalSet) grow() {
	newSize := uint64(len(st.slots)) * 2
	newSlots := make([]strSetSlot, newSize)
	newMask := newSize - 1
	for _, s := range st.slots {
		if s.firstRow == 0 {
			continue
		}
		pos := s.hash & newMask
		for newSlots[pos].firstRow != 0 {
			pos = (pos + 1) & newMask
		}
		newSlots[pos] = s
	}
	st.slots = newSlots
	st.mask = newMask
}

func (st *strLocalSet) insert(data []byte, offsets []int32, rowIdx int, h uint64) {
	rBytes := data[offsets[rowIdx]:offsets[rowIdx+1]]
	pos := h & st.mask
	for {
		s := &st.slots[pos]
		if s.firstRow == 0 {
			s.hash = h
			s.firstRow = int32(rowIdx + 1)
			st.firstRows = append(st.firstRows, int32(rowIdx))
			st.firstHash = append(st.firstHash, h)
			if len(st.firstRows)*2 >= len(st.slots) {
				st.grow()
			}
			return
		}
		if s.hash == h {
			fr := s.firstRow - 1
			if bytes.Equal(rBytes, data[offsets[fr]:offsets[fr+1]]) {
				return
			}
		}
		pos = (pos + 1) & st.mask
	}
}

// collectUniqueStringRows returns the 0-based row indices of first occurrences
// of unique non-null strings in sa, using parallel thread-local hash sets.
func collectUniqueStringRows(sa *array.StringArray) []int32 {
	n := sa.Len()
	data := sa.Data()
	offsets := sa.Offsets()
	validity := sa.Validity()

	nWorkers := runtime.GOMAXPROCS(0)
	if n < 16384 || nWorkers <= 1 {
		st := newStrLocalSet(32)
		if validity == nil {
			for i := 0; i < n; i++ {
				h := hashBytesSeries(data[offsets[i]:offsets[i+1]])
				st.insert(data, offsets, i, h)
			}
		} else {
			for i := 0; i < n; i++ {
				if validity.IsSet(i) {
					h := hashBytesSeries(data[offsets[i]:offsets[i+1]])
					st.insert(data, offsets, i, h)
				}
			}
		}
		return st.firstRows
	}

	chunkSize := (n + nWorkers - 1) / nWorkers
	localSets := make([]strLocalSet, nWorkers)
	var wg sync.WaitGroup
	for w := 0; w < nWorkers; w++ {
		start := w * chunkSize
		end := start + chunkSize
		if end > n {
			end = n
		}
		if start >= end {
			break
		}
		wg.Add(1)
		go func(wid, s, e int) {
			defer wg.Done()
			st := newStrLocalSet(32)
			if validity == nil {
				for i := s; i < e; i++ {
					h := hashBytesSeries(data[offsets[i]:offsets[i+1]])
					st.insert(data, offsets, i, h)
				}
			} else {
				for i := s; i < e; i++ {
					if validity.IsSet(i) {
						h := hashBytesSeries(data[offsets[i]:offsets[i+1]])
						st.insert(data, offsets, i, h)
					}
				}
			}
			localSets[wid] = st
		}(w, start, end)
	}
	wg.Wait()

	globalSet := newStrLocalSet(len(localSets[0].firstRows))
	for w := 0; w < nWorkers; w++ {
		ls := &localSets[w]
		for k, fr := range ls.firstRows {
			globalSet.insert(data, offsets, int(fr), ls.firstHash[k])
		}
	}
	return globalSet.firstRows
}

func uniqueStringParallel(name string, sa *array.StringArray) *Series {
	rows := collectUniqueStringRows(sa)
	srcData := sa.Data()
	srcOffs := sa.Offsets()

	totalBytes := 0
	for _, r := range rows {
		totalBytes += int(srcOffs[r+1] - srcOffs[r])
	}
	outData := make([]byte, totalBytes)
	outOffs := make([]int32, len(rows)+1)
	pos := int32(0)
	for i, r := range rows {
		s, e := srcOffs[r], srcOffs[r+1]
		ln := e - s
		if ln > 0 {
			copy(outData[pos:pos+ln], srcData[s:e])
			pos += ln
		}
		outOffs[i+1] = pos
	}
	return New(name, array.NewStringArrayFromBytes(outData, outOffs, nil))
}

func countUniqueStringFast(s *Series) int {
	sa, ok := s.arr.(*array.StringArray)
	if !ok {
		return 0
	}
	if sa.Len() == 0 {
		return 0
	}
	return len(collectUniqueStringRows(sa))
}
